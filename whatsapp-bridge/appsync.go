package main

// Sincronização com o app Central de Conversas:
//   - mensagens recebidas ao vivo entram numa fila local (app_fila) e são enviadas a POST /api/public/ingest,
//     com nova tentativa se o app estiver fora do ar;
//   - a fila de saída do app (GET /api/public/outbox) é enviada pelo WhatsApp e recebe baixa (enviada/falhou).
// O histórico sincronizado ao conectar NÃO vai para o app, para não disparar respostas automáticas em conversas antigas.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

const (
	maxArquivoApp  = 15 * 1024 * 1024 // arquivos maiores vão sem o conteúdo (só o nome)
	intervaloEnvio = 2 * time.Second  // pausa entre mensagens enviadas pelo WhatsApp (evita automação agressiva)
)

var (
	appBase  = strings.TrimRight(os.Getenv("APP_BASE_URL"), "/")
	appToken = os.Getenv("APP_TOKEN")
	appHTTP  = &http.Client{Timeout: 60 * time.Second}
	soDigito = regexp.MustCompile(`\D`)
)

func appAtivo() bool { return appBase != "" && appToken != "" }

func criarTabelasApp(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS app_fila (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			msg_id TEXT UNIQUE,
			chat_jid TEXT,
			payload TEXT,
			tem_arquivo INTEGER DEFAULT 0,
			tentativas INTEGER DEFAULT 0,
			proxima TIMESTAMP,
			ultimo_erro TEXT,
			criado TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		);
		CREATE TABLE IF NOT EXISTS app_contatos (
			telefone TEXT PRIMARY KEY,
			jid TEXT
		);
		CREATE TABLE IF NOT EXISTS app_enviadas (
			msg_id TEXT PRIMARY KEY,
			status TEXT,
			erro TEXT,
			em TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		);
		CREATE TABLE IF NOT EXISTS app_config (
			chave TEXT PRIMARY KEY,
			valor TEXT
		);
		CREATE TABLE IF NOT EXISTS app_saida (
			id TEXT PRIMARY KEY,
			status TEXT,
			id_externo TEXT,
			erro TEXT,
			baixa_ok INTEGER DEFAULT 0,
			criado TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		);
	`)
	return err
}

// ---------- entrada ----------

type contextoComInfo interface{ GetContextInfo() *waProto.ContextInfo }

// infoAnuncio procura o ContextInfo da mensagem e devolve os dados de anúncio (click-to-WhatsApp).
func infoAnuncio(m *waProto.Message) *waProto.ContextInfo_ExternalAdReplyInfo {
	if m == nil {
		return nil
	}
	candidatos := []contextoComInfo{
		m.GetExtendedTextMessage(), m.GetImageMessage(), m.GetVideoMessage(),
		m.GetAudioMessage(), m.GetDocumentMessage(), m.GetStickerMessage(),
	}
	for _, c := range candidatos {
		if c == nil || isNilInterface(c) {
			continue
		}
		if ci := c.GetContextInfo(); ci != nil && ci.GetExternalAdReply() != nil {
			return ci.GetExternalAdReply()
		}
	}
	return nil
}

func isNilInterface(c contextoComInfo) bool {
	switch v := c.(type) {
	case *waProto.ExtendedTextMessage:
		return v == nil
	case *waProto.ImageMessage:
		return v == nil
	case *waProto.VideoMessage:
		return v == nil
	case *waProto.AudioMessage:
		return v == nil
	case *waProto.DocumentMessage:
		return v == nil
	case *waProto.StickerMessage:
		return v == nil
	}
	return false
}

func mimeDaMensagem(m *waProto.Message) string {
	switch {
	case m.GetImageMessage() != nil:
		return m.GetImageMessage().GetMimetype()
	case m.GetVideoMessage() != nil:
		return m.GetVideoMessage().GetMimetype()
	case m.GetAudioMessage() != nil:
		return m.GetAudioMessage().GetMimetype()
	case m.GetDocumentMessage() != nil:
		return m.GetDocumentMessage().GetMimetype()
	}
	return ""
}

func nulo(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

// telefoneDoContato devolve o número (só dígitos) de quem enviou, convertendo LID em telefone quando possível.
func telefoneDoContato(client *whatsmeow.Client, info types.MessageInfo) string {
	chat := info.Chat
	if chat.Server == types.DefaultUserServer {
		return chat.User
	}
	if chat.Server == types.HiddenUserServer { // LID
		if info.SenderAlt.Server == types.DefaultUserServer && !info.IsFromMe {
			return info.SenderAlt.User
		}
		if info.RecipientAlt.Server == types.DefaultUserServer && info.IsFromMe {
			return info.RecipientAlt.User
		}
		if pn, err := client.Store.LIDs.GetPNForLID(context.Background(), chat.ToNonAD()); err == nil && !pn.IsEmpty() {
			return pn.User
		}
	}
	return chat.User
}

// enfileirarParaApp coloca uma mensagem recebida ao vivo na fila de envio ao app.
func enfileirarParaApp(client *whatsmeow.Client, store *MessageStore, msg *events.Message, content, mediaType, filename string, logger waLog.Logger) {
	if !appAtivo() || client.Store.ID == nil {
		return
	}
	info := msg.Info
	// Mensagens enviadas pelo próprio celular só vão quando o app aceitar direcao "saida" (APP_SAIDAS_CELULAR=1)
	if info.IsFromMe && os.Getenv("APP_SAIDAS_CELULAR") != "1" {
		return
	}
	if info.IsGroup || info.Chat.Server == types.BroadcastServer || info.Chat.Server == types.NewsletterServer {
		return
	}
	if info.Chat.Server != types.DefaultUserServer && info.Chat.Server != types.HiddenUserServer {
		return
	}
	if historyDays > 0 && info.Timestamp.Before(time.Now().AddDate(0, 0, -historyDays)) {
		return
	}

	telefone := telefoneDoContato(client, info)
	store.db.Exec(`INSERT INTO app_contatos (telefone, jid) VALUES (?, ?) ON CONFLICT(telefone) DO UPDATE SET jid = excluded.jid`,
		telefone, info.Chat.ToNonAD().String())

	payload := map[string]interface{}{
		"canal":          "whatsapp",
		"numero_destino": "+" + client.Store.ID.User,
		"remetente":      "+" + telefone,
		"nome_remetente": nulo(info.PushName),
		"texto":          nulo(content),
		"id_externo":     info.ID,
		"recebido_em":    info.Timestamp.UTC().Format(time.RFC3339),
	}
	if info.IsFromMe {
		// Enviada pelo celular: remetente continua sendo o cliente (o outro lado da conversa)
		payload["direcao"] = "saida"
		payload["nome_remetente"] = nil
	}
	if ad := infoAnuncio(msg.Message); ad != nil {
		payload["ad_id"] = nulo(ad.GetSourceID())
		payload["ctwa_clid"] = nulo(ad.GetCtwaClid())
		payload["source_url"] = nulo(ad.GetSourceURL())
		payload["headline"] = nulo(ad.GetTitle())
		payload["anuncio"] = nulo(ad.GetBody())
		logger.Infof("Mensagem de anúncio: ad_id=%s ctwa_clid=%s", ad.GetSourceID(), ad.GetCtwaClid())
	}
	temArquivo := 0
	if mediaType != "" {
		temArquivo = 1
		payload["arquivo"] = map[string]interface{}{"tipo": nulo(mimeDaMensagem(msg.Message)), "nome": filename}
	}
	var ja int
	if store.db.QueryRow(`SELECT 1 FROM app_enviadas WHERE msg_id = ?`, info.ID).Scan(&ja) == nil {
		return // já confirmada pelo app
	}
	b, _ := json.Marshal(payload)
	_, err := store.db.Exec(`INSERT OR IGNORE INTO app_fila (msg_id, chat_jid, payload, tem_arquivo, proxima) VALUES (?, ?, ?, ?, ?)`,
		info.ID, info.Chat.String(), string(b), temArquivo, time.Now())
	if err != nil {
		logger.Warnf("Falha ao enfileirar mensagem para o app: %v", err)
	}
}

func appRequest(method, path string, corpo interface{}, saida interface{}) (int, error) {
	var r io.Reader
	if corpo != nil {
		b, _ := json.Marshal(corpo)
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, appBase+path, r)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+appToken)
	if corpo != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := appHTTP.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if saida != nil {
		return resp.StatusCode, json.Unmarshal(b, saida)
	}
	return resp.StatusCode, nil
}

// enviarFilaParaApp envia as mensagens pendentes da fila local ao app.
func enviarFilaParaApp(client *whatsmeow.Client, store *MessageStore, logger waLog.Logger) {
	rows, err := store.db.Query(`SELECT id, msg_id, chat_jid, payload, tem_arquivo, tentativas FROM app_fila WHERE proxima <= ? ORDER BY id LIMIT 20`, time.Now())
	if err != nil {
		return
	}
	type item struct {
		id                    int64
		msgID, chatJID, carga string
		arquivo, tentativas   int
	}
	var itens []item
	for rows.Next() {
		var it item
		if rows.Scan(&it.id, &it.msgID, &it.chatJID, &it.carga, &it.arquivo, &it.tentativas) == nil {
			itens = append(itens, it)
		}
	}
	rows.Close()

	for _, it := range itens {
		var payload map[string]interface{}
		json.Unmarshal([]byte(it.carga), &payload)
		if it.arquivo == 1 {
			anexarArquivo(client, store, payload, it.msgID, it.chatJID, logger)
		}
		status, err := appRequest("POST", "/api/public/ingest", payload, nil)
		switch {
		case err == nil:
			store.db.Exec(`INSERT OR REPLACE INTO app_enviadas (msg_id, status) VALUES (?, 'ok')`, it.msgID)
			store.db.Exec(`DELETE FROM app_fila WHERE id = ?`, it.id)
		case status == 400 || status == 413 || status == 422:
			// Dados recusados pelo app: não adianta repetir, mas fica registrado (aparece no status)
			logger.Warnf("App recusou a mensagem %s: %v", it.msgID, err)
			store.db.Exec(`INSERT OR REPLACE INTO app_enviadas (msg_id, status, erro) VALUES (?, 'recusada', ?)`, it.msgID, err.Error())
			store.db.Exec(`DELETE FROM app_fila WHERE id = ?`, it.id)
		default:
			espera := time.Duration(1<<min(it.tentativas, 7)) * 5 * time.Second // 5 s ... ~10 min
			store.db.Exec(`UPDATE app_fila SET tentativas = tentativas + 1, proxima = ?, ultimo_erro = ? WHERE id = ?`,
				time.Now().Add(espera), err.Error(), it.id)
			logger.Warnf("Falha ao enviar mensagem %s ao app (nova tentativa em %s): %v", it.msgID, espera, err)
			return // app fora do ar: tenta o resto depois
		}
	}
}

// anexarArquivo baixa a mídia da mensagem e coloca no payload em base64.
func anexarArquivo(client *whatsmeow.Client, store *MessageStore, payload map[string]interface{}, msgID, chatJID string, logger waLog.Logger) {
	arq, _ := payload["arquivo"].(map[string]interface{})
	if arq == nil {
		arq = map[string]interface{}{}
	}
	ok, _, _, caminho, err := downloadMedia(client, store, msgID, chatJID)
	if !ok || err != nil {
		logger.Warnf("Não foi possível baixar a mídia de %s: %v", msgID, err)
		delete(payload, "arquivo")
		if payload["texto"] == nil {
			payload["texto"] = "[arquivo não disponível]"
		}
		return
	}
	dados, err := os.ReadFile(caminho)
	if err != nil || len(dados) > maxArquivoApp {
		delete(payload, "arquivo")
		if payload["texto"] == nil {
			payload["texto"] = fmt.Sprintf("[arquivo grande não enviado: %s]", filepath.Base(caminho))
		}
		return
	}
	tipo, _ := arq["tipo"].(string)
	if tipo == "" {
		tipo = http.DetectContentType(dados)
	}
	arq["tipo"] = tipo
	arq["base64"] = "data:" + tipo + ";base64," + base64.StdEncoding.EncodeToString(dados)
	payload["arquivo"] = arq
}

// ---------- saída ----------

type itemSaida struct {
	ID           string `json:"id"`
	Canal        string `json:"canal"`
	NumeroOrigem string `json:"numero_origem"`
	Destinatario string `json:"destinatario"`
	Texto        string `json:"texto"`
	Arquivo      *struct {
		URL  string `json:"url"`
		Tipo string `json:"tipo"`
		Nome string `json:"nome"`
	} `json:"arquivo"`
}

func darBaixaSaida(store *MessageStore, id, status, idExterno, erro string, logger waLog.Logger) {
	corpo := map[string]interface{}{"id": id, "status": status, "id_externo": nulo(idExterno), "erro": nulo(erro)}
	if _, err := appRequest("POST", "/api/public/outbox", corpo, nil); err != nil {
		logger.Warnf("Falha ao dar baixa na mensagem %s: %v", id, err)
		return
	}
	store.db.Exec(`UPDATE app_saida SET baixa_ok = 1 WHERE id = ?`, id)
}

// processarSaida lê a fila de saída do app e envia as mensagens deste número.
func processarSaida(client *whatsmeow.Client, store *MessageStore, logger waLog.Logger) {
	if client.Store.ID == nil || !client.IsConnected() {
		return
	}
	meuNumero := client.Store.ID.User

	// Baixas que falharam antes (mensagem já enviada, app fora do ar)
	if rows, err := store.db.Query(`SELECT id, status, COALESCE(id_externo,''), COALESCE(erro,'') FROM app_saida WHERE baixa_ok = 0`); err == nil {
		type pend struct{ id, st, ext, erro string }
		var lista []pend
		for rows.Next() {
			var p pend
			if rows.Scan(&p.id, &p.st, &p.ext, &p.erro) == nil {
				lista = append(lista, p)
			}
		}
		rows.Close()
		for _, p := range lista {
			darBaixaSaida(store, p.id, p.st, p.ext, p.erro, logger)
		}
	}

	var r struct {
		Mensagens []itemSaida `json:"mensagens"`
	}
	if _, err := appRequest("GET", "/api/public/outbox?limite=20", nil, &r); err != nil {
		logger.Warnf("Falha ao ler a fila de saída: %v", err)
		return
	}
	for _, m := range r.Mensagens {
		if m.Canal != "whatsapp" || soDigito.ReplaceAllString(m.NumeroOrigem, "") != meuNumero {
			continue
		}
		// Já enviada antes (ex.: baixa não chegou ao app)? Só repete a baixa.
		var jaStatus string
		if store.db.QueryRow(`SELECT status FROM app_saida WHERE id = ?`, m.ID).Scan(&jaStatus) == nil {
			continue
		}
		status, idExterno, erro := enviarItem(client, store, m, logger)
		store.db.Exec(`INSERT OR REPLACE INTO app_saida (id, status, id_externo, erro, baixa_ok) VALUES (?, ?, ?, ?, 0)`, m.ID, status, idExterno, erro)
		darBaixaSaida(store, m.ID, status, idExterno, erro, logger)
		time.Sleep(intervaloEnvio)
	}
}

func destinoJID(store *MessageStore, destinatario string) string {
	tel := soDigito.ReplaceAllString(strings.Split(destinatario, "@")[0], "")
	var jid string
	if store.db.QueryRow(`SELECT jid FROM app_contatos WHERE telefone = ?`, tel).Scan(&jid) == nil && jid != "" {
		return jid
	}
	return tel + "@" + types.DefaultUserServer
}

func enviarItem(client *whatsmeow.Client, store *MessageStore, m itemSaida, logger waLog.Logger) (status, idExterno, erro string) {
	destino := destinoJID(store, m.Destinatario)
	caminho := ""
	if m.Arquivo != nil && m.Arquivo.URL != "" {
		var err error
		caminho, err = baixarAnexo(m)
		if err != nil {
			return "falhou", "", "não foi possível baixar o arquivo: " + err.Error()
		}
		defer os.Remove(caminho)
	}
	if m.Texto == "" && caminho == "" {
		return "falhou", "", "mensagem vazia"
	}
	ok, info, id := sendWhatsAppMessageID(client, destino, m.Texto, caminho)
	if !ok {
		logger.Warnf("Falha ao enviar %s para %s: %s", m.ID, destino, info)
		return "falhou", "", info
	}
	logger.Infof("Mensagem do app %s enviada para %s", m.ID, destino)
	return "enviada", id, ""
}

func baixarAnexo(m itemSaida) (string, error) {
	resp, err := appHTTP.Get(m.Arquivo.URL)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	nome := filepath.Base(m.Arquivo.Nome)
	if nome == "" || nome == "." {
		nome = "arquivo"
	}
	if filepath.Ext(nome) == "" {
		if exts, _ := mimeExt(m.Arquivo.Tipo); exts != "" {
			nome += exts
		}
	}
	dir := storePath("saida")
	os.MkdirAll(dir, 0755)
	caminho := filepath.Join(dir, m.ID+"_"+nome)
	f, err := os.Create(caminho)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(f, io.LimitReader(resp.Body, 64<<20))
	f.Close()
	return caminho, err
}

// ---------- laços ----------

func iniciarSincronizacaoApp(client *whatsmeow.Client, store *MessageStore, logger waLog.Logger, stop <-chan struct{}) {
	if err := criarTabelasApp(store.db); err != nil {
		logger.Errorf("Falha ao criar tabelas de sincronização: %v", err)
		return
	}
	if !appAtivo() {
		logger.Warnf("APP_BASE_URL/APP_TOKEN não definidos: mensagens não serão enviadas ao app")
		return
	}
	http.HandleFunc("/api/sync", handlerSync(store))
	iniciarReconciliacao(client, store, logger, stop)
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				enviarFilaParaApp(client, store, logger)
			}
		}
	}()
	go func() {
		t := time.NewTicker(3 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				processarSaida(client, store, logger)
			}
		}
	}()
}

// mimeExt devolve uma extensão de arquivo para o tipo MIME (ex.: application/pdf -> .pdf).
func mimeExt(tipo string) (string, error) {
	exts, err := mime.ExtensionsByType(strings.Split(tipo, ";")[0])
	if err != nil || len(exts) == 0 {
		return "", err
	}
	return exts[0], nil
}

// enfileirarReacao manda ao app uma reação (emoji) feita sobre uma mensagem. Ativado por APP_REACOES=1.
func enfileirarReacao(client *whatsmeow.Client, store *MessageStore, msg *events.Message, reacao *waProto.ReactionMessage, logger waLog.Logger) {
	if !appAtivo() || client.Store.ID == nil || os.Getenv("APP_REACOES") != "1" {
		return
	}
	info := msg.Info
	if info.IsGroup || (info.Chat.Server != types.DefaultUserServer && info.Chat.Server != types.HiddenUserServer) {
		return
	}
	if info.IsFromMe && os.Getenv("APP_SAIDAS_CELULAR") != "1" {
		return
	}
	alvo := reacao.GetKey().GetID()
	if alvo == "" {
		return
	}
	direcao := "entrada"
	if info.IsFromMe {
		direcao = "saida"
	}
	payload := map[string]interface{}{
		"tipo":            "reacao",
		"canal":           "whatsapp",
		"numero_destino":  "+" + client.Store.ID.User,
		"remetente":       "+" + telefoneDoContato(client, info),
		"id_externo_alvo": alvo,
		"emoji":           reacao.GetText(), // vazio = reação removida
		"direcao":         direcao,
		"recebido_em":     info.Timestamp.UTC().Format(time.RFC3339),
	}
	b, _ := json.Marshal(payload)
	if _, err := store.db.Exec(`INSERT OR IGNORE INTO app_fila (msg_id, chat_jid, payload, tem_arquivo, proxima) VALUES (?, ?, ?, 0, ?)`,
		info.ID, info.Chat.String(), string(b), time.Now()); err != nil {
		logger.Warnf("Falha ao enfileirar reação: %v", err)
	}
}
