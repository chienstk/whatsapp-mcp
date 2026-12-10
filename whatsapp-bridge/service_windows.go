//go:build windows

package main

import (
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/windows/svc"
)

// serviceMode indica que a ponte está rodando como serviço do Windows (sem console).
var serviceMode bool

type bridgeService struct {
	port int
}

// Execute é chamado pelo gerenciador de serviços do Windows.
func (s *bridgeService) Execute(args []string, req <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		runBridge(s.port, stop)
		close(done)
	}()

	status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}

	for {
		select {
		case <-done:
			// A ponte parou sozinha (queda, sem login...): sai com erro para o Windows reiniciar o serviço.
			fmt.Printf("%s ponte encerrou sem pedido de parada; saindo com erro para reinício automático\n", time.Now().Format(time.RFC3339))
			return true, 1
		case c := <-req:
			switch c.Cmd {
			case svc.Interrogate:
				status <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				status <- svc.Status{State: svc.StopPending}
				close(stop)
				select {
				case <-done:
				case <-time.After(15 * time.Second):
				}
				return false, 0
			}
		}
	}
}

// runAsServiceIfNeeded roda a ponte como serviço quando iniciada pelo Windows. Retorna true nesse caso.
func runAsServiceIfNeeded(port int) bool {
	isService, err := svc.IsWindowsService()
	if err != nil || !isService {
		return false
	}
	serviceMode = true

	// Sem console: grava a saída em <pasta de dados>\bridge.log
	if err := os.MkdirAll(storeDir, 0755); err == nil {
		if f, err := os.OpenFile(storePath("bridge.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644); err == nil {
			os.Stdout = f
			os.Stderr = f
		}
	}

	if err := svc.Run("whatsapp-bridge", &bridgeService{port: port}); err != nil {
		fmt.Printf("erro no serviço: %v\n", err)
		os.Exit(1)
	}
	return true
}
