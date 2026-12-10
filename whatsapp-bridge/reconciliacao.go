package main

// Reconciliação: a cada 10 minutos confere se toda mensagem individual guardada no banco local
// (desde que a sincronização com o app foi ligada, no máximo 1 dia) foi confirmada pelo app.
// As que faltarem voltam para a fila. Também expõe GET /api/sync com os contadores.

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// inicioSync é o momento em que a sincronização com o app foi ligada neste número.
// Mensagens anteriores (histórico) nunca são enviadas.
func inicioSync(db *sql.DB) time.Time {
	var v string
	if db.QueryRow(`SELECT valor FROM app_config WHERE chave = 'inicio'`).Scan(&v) == nil {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			return t
		}
	}
	agora := time.Now()
	db.Exec(`INSERT OR REPLACE INTO app_config (chave, valor) VALUES ('inicio', ?)`, agora.Format(time.RFC3339))
	return agora
}

func reconciliar(client *whatsmeow.Client, store *MessageStore, logger waLog.Logger) {
	if client.Store.ID == nil {
		return
	}
	desde := inicioSync(store.db)
	if limite := time.Now().AddDate(0, 0, -1); desde.Before(limite) {
		desde = limite
	}
	ate := time.Now().Add(-2 * time.Minute) // dá tempo da fila normal trabalhar
	incluirMinhas := os.Getenv("APP_SAIDAS_CELULAR") == "1"

	rows, err := store.db.Query(`
		SELECT m.id, m.chat_jid, COALESCE(m.content,''), m.timestamp, m.is_from_me, COALESCE(m.media_type,''), COALESCE(m.filename,'')
		FROM messages m
		WHERE (m.chat_jid LIKE '%@s.whatsapp.net' OR m.chat_jid LIKE '%@lid')
		  AND NOT EXISTS (SELECT 1 FROM app_enviadas e WHERE e.msg_id = m.id)
		  AND NOT EXISTS (SELECT 1 FROM app_fila f WHERE f.msg_id = m.id)
		ORDER BY m.timestamp DESC LIMIT 2000`)
	if err != nil {
		logger.Warnf("Reconciliação: %v", err)
		return
	}
	type faltando struct {
		id, chat, texto, midia, arquivo string
		quando                          time.Time
		minha                           bool
	}
	var lista []faltando
	for rows.Next() {
		var f faltando
		if rows.Scan(&f.id, &f.chat, &f.texto, &f.quando, &f.minha, &f.midia, &f.arquivo) != nil {
			continue
		}
		if f.quando.Before(desde) || f.quando.After(ate) || (f.minha && !incluirMinhas) {
			continue
		}
		if f.texto == "" && f.midia == "" {
			continue
		}
		lista = append(lista, f)
	}
	rows.Close()

	for _, f := range lista {
		jid, err := types.ParseJID(f.chat)
		if err != nil {
			continue
		}
		info := types.MessageInfo{MessageSource: types.MessageSource{Chat: jid, IsFromMe: f.minha}, ID: f.id, Timestamp: f.quando}
		telefone := telefoneDoContato(client, info)
		payload := map[string]interface{}{
			"canal":          "whatsapp",
			"numero_destino": "+" + client.Store.ID.User,
			"remetente":      "+" + telefone,
			"texto":          nulo(f.texto),
			"id_externo":     f.id,
			"recebido_em":    f.quando.UTC().Format(time.RFC3339),
		}
		if f.minha {
			payload["direcao"] = "saida"
		}
		temArquivo := 0
		if f.midia != "" {
			temArquivo = 1
			payload["arquivo"] = map[string]interface{}{"nome": f.arquivo}
		}
		b, _ := json.Marshal(payload)
		store.db.Exec(`INSERT OR IGNORE INTO app_fila (msg_id, chat_jid, payload, tem_arquivo, proxima) VALUES (?, ?, ?, ?, ?)`,
			f.id, f.chat, string(b), temArquivo, time.Now())
	}
	if len(lista) > 0 {
		logger.Warnf("Reconciliação: %d mensagem(ns) sem confirmação do app voltaram para a fila", len(lista))
	}
}

func iniciarReconciliacao(client *whatsmeow.Client, store *MessageStore, logger waLog.Logger, stop <-chan struct{}) {
	inicioSync(store.db)
	go func() {
		t := time.NewTicker(10 * time.Minute)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				reconciliar(client, store, logger)
			}
		}
	}()
}

// handlerSync responde GET /api/sync com os contadores da sincronização.
func handlerSync(store *MessageStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		out := map[string]interface{}{}
		var n int
		store.db.QueryRow(`SELECT COUNT(*) FROM app_fila`).Scan(&n)
		out["fila_pendente"] = n
		var maisAntiga sql.NullString
		store.db.QueryRow(`SELECT MIN(criado) FROM app_fila`).Scan(&maisAntiga)
		if maisAntiga.Valid {
			out["fila_mais_antiga"] = maisAntiga.String
		}
		var erro sql.NullString
		store.db.QueryRow(`SELECT ultimo_erro FROM app_fila WHERE ultimo_erro IS NOT NULL ORDER BY id DESC LIMIT 1`).Scan(&erro)
		if erro.Valid {
			out["ultimo_erro"] = erro.String
		}
		store.db.QueryRow(`SELECT COUNT(*) FROM app_enviadas WHERE status = 'ok' AND em >= datetime('now','-1 day')`).Scan(&n)
		out["enviadas_24h"] = n
		store.db.QueryRow(`SELECT COUNT(*) FROM app_enviadas WHERE status = 'recusada'`).Scan(&n)
		out["recusadas"] = n
		store.db.QueryRow(`SELECT COUNT(*) FROM app_saida WHERE status = 'falhou'`).Scan(&n)
		out["saida_falhas"] = n
		store.db.QueryRow(`SELECT COUNT(*) FROM app_saida WHERE baixa_ok = 0`).Scan(&n)
		out["saida_baixa_pendente"] = n
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(out)
	}
}
