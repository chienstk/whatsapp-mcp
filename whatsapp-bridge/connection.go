package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/mdp/qrterminal"
	"go.mau.fi/whatsmeow"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// connectionState guarda o estado da conexÃ£o e o QR atual, para o gerenciador repassar ao app.
type connectionState struct {
	mu           sync.Mutex
	Status       string    `json:"status"` // aguardando_qr | conectado | desconectado | erro
	Numero       string    `json:"numero,omitempty"`
	QR           string    `json:"qr,omitempty"`
	QRExpiraEm   time.Time `json:"qr_expira_em,omitempty"`
	Erro         string    `json:"erro,omitempty"`
	AtualizadoEm time.Time `json:"atualizado_em"`
	pairing      bool
}

var conn = &connectionState{Status: "desconectado"}

func (c *connectionState) set(client *whatsmeow.Client, status, qr string, expira time.Time, erro string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Status, c.QR, c.QRExpiraEm, c.Erro = status, qr, expira, erro
	if client != nil && client.Store != nil && client.Store.ID != nil {
		c.Numero = "+" + client.Store.ID.User
	}
	c.AtualizadoEm = time.Now()
}

func (c *connectionState) snapshot() map[string]interface{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]interface{}{
		"status":        c.Status,
		"atualizado_em": c.AtualizadoEm,
	}
	if c.Numero != "" {
		out["numero"] = c.Numero
	}
	if c.QR != "" {
		out["qr"] = c.QR
		out["qr_expira_em"] = c.QRExpiraEm
	}
	if c.Erro != "" {
		out["erro"] = c.Erro
	}
	return out
}

func (c *connectionState) beginPairing() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pairing {
		return false
	}
	c.pairing = true
	return true
}

func (c *connectionState) endPairing() {
	c.mu.Lock()
	c.pairing = false
	c.mu.Unlock()
}

// startPairing inicia o pareamento por QR. O QR fica disponÃ­vel em GET /api/conexao
// (e Ã© impresso no terminal quando printTerminal for true).
func startPairing(client *whatsmeow.Client, logger waLog.Logger, printTerminal bool) error {
	if client.Store.ID != nil {
		return fmt.Errorf("nÃºmero jÃ¡ estÃ¡ conectado")
	}
	if !conn.beginPairing() {
		return fmt.Errorf("pareamento jÃ¡ em andamento")
	}
	if client.IsConnected() {
		client.Disconnect()
	}
	qrChan, err := client.GetQRChannel(context.Background())
	if err != nil {
		conn.endPairing()
		return err
	}
	if err := client.Connect(); err != nil {
		conn.endPairing()
		return err
	}

	go func() {
		defer conn.endPairing()
		for evt := range qrChan {
			switch evt.Event {
			case "code":
				conn.set(client, "aguardando_qr", evt.Code, time.Now().Add(evt.Timeout), "")
				if printTerminal {
					fmt.Println("\nScan this QR code with your WhatsApp app:")
					qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
				}
			case "success":
				logger.Infof("Pareamento concluÃ­do")
				conn.set(client, "conectado", "", time.Time{}, "")
			default:
				// timeout ou erro: ninguÃ©m escaneou a tempo; precisa de novo comando "conectar"
				logger.Warnf("Pareamento encerrado: %s", evt.Event)
				client.Disconnect()
				conn.set(client, "desconectado", "", time.Time{}, "qr "+evt.Event)
			}
		}
	}()
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func registerConnectionHandlers(client *whatsmeow.Client, logger waLog.Logger, logoutCh chan struct{}) {
	// Estado da conexÃ£o e QR atual
	http.HandleFunc("/api/conexao", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, conn.snapshot())
	})

	// Gera um QR para conectar o nÃºmero (sem tela)
	http.HandleFunc("/api/conectar", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"erro": "use POST"})
			return
		}
		if err := startPairing(client, logger, false); err != nil {
			writeJSON(w, http.StatusConflict, map[string]interface{}{"ok": false, "erro": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
	})

	// Desconecta o nÃºmero do WhatsApp (remove o aparelho do celular)
	http.HandleFunc("/api/desconectar", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"erro": "use POST"})
			return
		}
		if client.Store.ID == nil {
			writeJSON(w, http.StatusConflict, map[string]interface{}{"ok": false, "erro": "nÃºmero nÃ£o estÃ¡ conectado"})
			return
		}
		if err := client.Logout(context.Background()); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"ok": false, "erro": err.Error()})
			return
		}
		conn.set(client, "desconectado", "", time.Time{}, "logout")
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
		select {
		case logoutCh <- struct{}{}:
		default:
		}
	})
}
