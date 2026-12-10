// Gerenciador da Central de Mensagens: um único serviço do Windows que
//   - sobe e vigia uma ponte do WhatsApp por número (numeros.json), reiniciando a que cair;
//   - envia ao app o estado de cada número e o QR para conectar (tipo "conexao");
//   - envia o ping de saúde a cada minuto;
//   - executa os comandos do app (nova_instancia, conectar, desconectar).
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	baseDir   = flag.String("base", `C:\central-mensagens`, "pasta base (bin, instancias, numeros.json, .env)")
	bridgeExe string
	appEnv    map[string]string
)

// ---------- configuração ----------

type Instancia struct {
	Nome   string `json:"nome"`
	Numero string `json:"numero"`
	Porta  int    `json:"porta"`
}

type Config struct {
	Instancias []Instancia `json:"instancias"`
}

var (
	cfgMu   sync.Mutex
	nomeRe  = regexp.MustCompile(`^[a-z0-9_-]{1,60}$`)
	digitos = regexp.MustCompile(`\D`)
)

func configPath() string { return filepath.Join(*baseDir, "numeros.json") }

func lerConfig() (Config, error) {
	var c Config
	b, err := os.ReadFile(configPath())
	if err != nil {
		return c, err
	}
	err = json.Unmarshal(b, &c)
	return c, err
}

func salvarConfig(c Config) error {
	b, _ := json.MarshalIndent(c, "", "  ")
	tmp := configPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, configPath())
}

func normalizarNumero(n string) string {
	d := digitos.ReplaceAllString(n, "")
	if d == "" {
		return ""
	}
	return "+" + d
}

func lerEnv(path string) map[string]string {
	env := map[string]string{}
	b, err := os.ReadFile(path)
	if err != nil {
		return env
	}
	for _, linha := range strings.Split(string(b), "\n") {
		linha = strings.TrimSpace(linha)
		if linha == "" || strings.HasPrefix(linha, "#") {
			continue
		}
		if k, v, ok := strings.Cut(linha, "="); ok {
			env[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return env
}

// ---------- cliente do app ----------

type App struct {
	base, token string
	http        *http.Client
}

func (a *App) req(method, path string, corpo interface{}, saida interface{}) error {
	var r io.Reader
	if corpo != nil {
		b, _ := json.Marshal(corpo)
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, a.base+path, r)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	if corpo != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s %s: HTTP %d %s", method, path, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if saida != nil {
		return json.Unmarshal(b, saida)
	}
	return nil
}

// ---------- supervisão das pontes ----------

type Ponte struct {
	inst    Instancia
	pararCh chan struct{}
	feito   chan struct{}
}

var (
	pontesMu sync.Mutex
	pontes   = map[string]*Ponte{}
)

func storeDir(nome string) string { return filepath.Join(*baseDir, "instancias", nome, "store") }

// iniciarPonte sobe a ponte de uma instância e a reinicia sempre que cair.
func iniciarPonte(inst Instancia) {
	pontesMu.Lock()
	defer pontesMu.Unlock()
	if _, ok := pontes[inst.Nome]; ok {
		return
	}
	p := &Ponte{inst: inst, pararCh: make(chan struct{}), feito: make(chan struct{})}
	pontes[inst.Nome] = p
	go p.loop()
}

func (p *Ponte) loop() {
	defer close(p.feito)
	espera := 5 * time.Second
	dir := storeDir(p.inst.Nome)
	os.MkdirAll(dir, 0755)
	for {
		logf, _ := os.OpenFile(filepath.Join(dir, "bridge.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
		cmd := novoProcesso(bridgeExe, "-port", fmt.Sprint(p.inst.Porta), "-store", dir, "-headless")
		cmd.Stdout, cmd.Stderr = logf, logf
		cmd.Env = os.Environ()
		for k, v := range appEnv {
			if strings.HasPrefix(k, "APP_") {
				cmd.Env = append(cmd.Env, k+"="+v)
			}
		}
		inicio := time.Now()
		log.Printf("[%s] iniciando ponte na porta %d", p.inst.Nome, p.inst.Porta)
		err := cmd.Start()
		if err == nil {
			anexarAoJob(cmd)
			fim := make(chan error, 1)
			go func() { fim <- cmd.Wait() }()
			select {
			case err = <-fim:
			case <-p.pararCh:
				cmd.Process.Kill()
				<-fim
				if logf != nil {
					logf.Close()
				}
				log.Printf("[%s] ponte parada", p.inst.Nome)
				return
			}
		}
		if logf != nil {
			logf.Close()
		}
		if time.Since(inicio) > 5*time.Minute {
			espera = 5 * time.Second
		}
		log.Printf("[%s] ponte encerrou (%v); reiniciando em %s", p.inst.Nome, err, espera)
		select {
		case <-time.After(espera):
		case <-p.pararCh:
			return
		}
		if espera < time.Minute {
			espera *= 2
		}
	}
}

func pararTodas() {
	pontesMu.Lock()
	lista := make([]*Ponte, 0, len(pontes))
	for _, p := range pontes {
		close(p.pararCh)
		lista = append(lista, p)
	}
	pontesMu.Unlock()
	for _, p := range lista {
		<-p.feito
	}
}

// ---------- API local de cada ponte ----------

var local = &http.Client{Timeout: 10 * time.Second}

type EstadoPonte struct {
	Status     string `json:"status"`
	Numero     string `json:"numero"`
	QR         string `json:"qr"`
	QRExpiraEm string `json:"qr_expira_em"`
	Erro       string `json:"erro"`
}

func estadoPonte(inst Instancia) EstadoPonte {
	resp, err := local.Get(fmt.Sprintf("http://127.0.0.1:%d/api/conexao", inst.Porta))
	if err != nil {
		return EstadoPonte{Status: "erro", Erro: "ponte fora do ar"}
	}
	defer resp.Body.Close()
	var e EstadoPonte
	if json.NewDecoder(resp.Body).Decode(&e) != nil {
		return EstadoPonte{Status: "erro", Erro: "resposta inválida da ponte"}
	}
	return e
}

func acaoPonte(inst Instancia, acao string) error {
	resp, err := local.Post(fmt.Sprintf("http://127.0.0.1:%d/api/%s", inst.Porta, acao), "application/json", nil)
	if err != nil {
		return fmt.Errorf("ponte fora do ar: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		var r struct {
			Erro string `json:"erro"`
		}
		json.NewDecoder(resp.Body).Decode(&r)
		return fmt.Errorf("%s", r.Erro)
	}
	return nil
}

// esperarPonte aguarda a API local da ponte responder.
func esperarPonte(inst Instancia, limite time.Duration) bool {
	fim := time.Now().Add(limite)
	for time.Now().Before(fim) {
		if estadoPonte(inst).Erro != "ponte fora do ar" {
			return true
		}
		time.Sleep(time.Second)
	}
	return false
}

// ---------- laços de trabalho ----------

// reportarEstados envia ao app o estado de cada número quando muda (e a cada minuto).
func reportarEstados(app *App, parar <-chan struct{}) {
	ultimo := map[string]string{}
	ultimoEnvio := map[string]time.Time{}
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-parar:
			return
		case <-t.C:
		}
		cfg, err := lerConfig()
		if err != nil {
			continue
		}
		for _, inst := range cfg.Instancias {
			e := estadoPonte(inst)
			numero := e.Numero
			if numero == "" {
				numero = inst.Numero
			}
			chave := e.Status + "|" + e.QR + "|" + e.Erro + "|" + numero
			if chave == ultimo[inst.Nome] && time.Since(ultimoEnvio[inst.Nome]) < time.Minute {
				continue
			}
			corpo := map[string]interface{}{
				"tipo": "conexao", "canal": "whatsapp", "instancia": inst.Nome,
				"numero": nuloSeVazio(numero), "status": e.Status,
				"qr": nuloSeVazio(e.QR), "qr_expira_em": nuloSeVazio(e.QRExpiraEm), "erro": nuloSeVazio(e.Erro),
			}
			if err := app.req("POST", "/api/public/ingest", corpo, nil); err != nil {
				log.Printf("[%s] falha ao enviar estado: %v", inst.Nome, err)
				continue
			}
			ultimo[inst.Nome], ultimoEnvio[inst.Nome] = chave, time.Now()
			// Guarda o número real no arquivo quando o login revela um número diferente
			if e.Status == "conectado" && e.Numero != "" && e.Numero != inst.Numero {
				atualizarNumero(inst.Nome, e.Numero)
			}
		}
	}
}

func nuloSeVazio(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

func atualizarNumero(nome, numero string) {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	cfg, err := lerConfig()
	if err != nil {
		return
	}
	for i := range cfg.Instancias {
		if cfg.Instancias[i].Nome == nome {
			cfg.Instancias[i].Numero = numero
		}
	}
	salvarConfig(cfg)
}

// enviarPings mantém os números "verdes" no painel do app.
func enviarPings(app *App, parar <-chan struct{}) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		cfg, err := lerConfig()
		if err == nil {
			numeros := []map[string]string{}
			for _, inst := range cfg.Instancias {
				if e := estadoPonte(inst); e.Status == "conectado" {
					n := e.Numero
					if n == "" {
						n = inst.Numero
					}
					numeros = append(numeros, map[string]string{"canal": "whatsapp", "numero": n})
				}
			}
			if err := app.req("POST", "/api/public/ingest", map[string]interface{}{"tipo": "ping", "numeros": numeros}, nil); err != nil {
				log.Printf("falha no ping: %v", err)
			}
		}
		select {
		case <-parar:
			return
		case <-t.C:
		}
	}
}

type Comando struct {
	ID        string `json:"id"`
	Tipo      string `json:"tipo"`
	Instancia string `json:"instancia"`
	Numero    string `json:"numero"`
}

// processarComandos lê a fila de comandos do app e executa cada um.
func processarComandos(app *App, parar <-chan struct{}) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-parar:
			return
		case <-t.C:
		}
		var r struct {
			Comandos []Comando `json:"comandos"`
		}
		if err := app.req("GET", "/api/public/comandos", nil, &r); err != nil {
			log.Printf("falha ao ler comandos: %v", err)
			continue
		}
		for _, c := range r.Comandos {
			err := executar(c)
			baixa := map[string]interface{}{"id": c.ID, "status": "feito"}
			if err != nil {
				baixa["status"], baixa["erro"] = "falhou", err.Error()
				log.Printf("comando %s (%s %s) falhou: %v", c.ID, c.Tipo, c.Instancia, err)
			} else {
				log.Printf("comando %s (%s %s) feito", c.ID, c.Tipo, c.Instancia)
			}
			if err := app.req("POST", "/api/public/comandos", baixa, nil); err != nil {
				log.Printf("falha ao dar baixa no comando %s: %v", c.ID, err)
			}
		}
	}
}

func acharInstancia(nome string) (Instancia, bool) {
	cfg, err := lerConfig()
	if err != nil {
		return Instancia{}, false
	}
	for _, i := range cfg.Instancias {
		if i.Nome == nome {
			return i, true
		}
	}
	return Instancia{}, false
}

func executar(c Comando) error {
	nome := strings.ToLower(strings.TrimSpace(c.Instancia))
	if !nomeRe.MatchString(nome) {
		return fmt.Errorf("nome de instância inválido: use letras minúsculas, números, - e _")
	}
	switch c.Tipo {
	case "nova_instancia":
		inst, existe := acharInstancia(nome)
		if !existe {
			var err error
			if inst, err = criarInstancia(nome, normalizarNumero(c.Numero)); err != nil {
				return err
			}
		}
		iniciarPonte(inst)
		if !esperarPonte(inst, 30*time.Second) {
			return fmt.Errorf("ponte não subiu a tempo")
		}
		return acaoPonte(inst, "conectar")
	case "conectar":
		inst, ok := acharInstancia(nome)
		if !ok {
			return fmt.Errorf("instância %s não existe", nome)
		}
		return acaoPonte(inst, "conectar")
	case "desconectar":
		inst, ok := acharInstancia(nome)
		if !ok {
			return fmt.Errorf("instância %s não existe", nome)
		}
		return acaoPonte(inst, "desconectar")
	default:
		return fmt.Errorf("comando desconhecido: %s", c.Tipo)
	}
}

func criarInstancia(nome, numero string) (Instancia, error) {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	cfg, err := lerConfig()
	if err != nil && !os.IsNotExist(err) {
		return Instancia{}, err
	}
	portas := []int{}
	for _, i := range cfg.Instancias {
		portas = append(portas, i.Porta)
	}
	sort.Ints(portas)
	porta := 8081
	for _, p := range portas {
		if p == porta {
			porta++
		}
	}
	inst := Instancia{Nome: nome, Numero: numero, Porta: porta}
	cfg.Instancias = append(cfg.Instancias, inst)
	if err := salvarConfig(cfg); err != nil {
		return Instancia{}, err
	}
	log.Printf("[%s] instância criada na porta %d", nome, porta)
	return inst, nil
}

// ---------- execução ----------

// rodar executa o gerenciador até o canal parar fechar.
func rodar(parar <-chan struct{}) {
	bridgeExe = filepath.Join(*baseDir, "bin", "whatsapp-bridge.exe")
	env := lerEnv(filepath.Join(*baseDir, ".env"))
	appEnv = env
	app := &App{base: strings.TrimRight(env["APP_BASE_URL"], "/"), token: env["APP_TOKEN"], http: &http.Client{Timeout: 30 * time.Second}}
	if app.base == "" || app.token == "" {
		log.Printf("APP_BASE_URL/APP_TOKEN ausentes em .env; nada será enviado ao app")
	}
	if err := criarJob(); err != nil {
		log.Printf("aviso: não foi possível criar o job de processos: %v", err)
	}

	cfg, err := lerConfig()
	if err != nil && !os.IsNotExist(err) {
		log.Printf("erro ao ler %s: %v", configPath(), err)
	}
	for _, inst := range cfg.Instancias {
		iniciarPonte(inst)
	}

	if app.base != "" && app.token != "" {
		go reportarEstados(app, parar)
		go enviarPings(app, parar)
		go processarComandos(app, parar)
	}

	<-parar
	log.Printf("parando pontes...")
	pararTodas()
}

func main() {
	flag.Parse()
	if rodarComoServico() {
		return
	}
	parar := make(chan struct{})
	sinais := make(chan os.Signal, 1)
	signal.Notify(sinais, syscall.SIGINT, syscall.SIGTERM)
	go func() { <-sinais; close(parar) }()
	rodar(parar)
}
