//go:build windows

package main

import (
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

// ---------- job object: se o gerenciador morrer, as pontes morrem junto ----------

var job windows.Handle

func criarJob() error {
	h, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(h, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(h)
		return err
	}
	job = h
	return nil
}

func novoProcesso(exe string, args ...string) *exec.Cmd {
	cmd := exec.Command(exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	return cmd
}

func anexarAoJob(cmd *exec.Cmd) {
	if job == 0 || cmd.Process == nil {
		return
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err != nil {
		return
	}
	defer windows.CloseHandle(h)
	windows.AssignProcessToJobObject(job, h)
}

// ---------- serviço do Windows ----------

type servico struct{}

func (servico) Execute(args []string, req <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}
	parar := make(chan struct{})
	feito := make(chan struct{})
	go func() { rodar(parar); close(feito) }()
	status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for {
		select {
		case <-feito:
			return true, 1 // terminou sozinho: erro, para o Windows reiniciar
		case c := <-req:
			switch c.Cmd {
			case svc.Interrogate:
				status <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				status <- svc.Status{State: svc.StopPending}
				close(parar)
				select {
				case <-feito:
				case <-time.After(20 * time.Second):
				}
				return false, 0
			}
		}
	}
}

func rodarComoServico() bool {
	ok, err := svc.IsWindowsService()
	if err != nil || !ok {
		return false
	}
	dir := filepath.Join(*baseDir, "logs")
	os.MkdirAll(dir, 0755)
	if f, err := os.OpenFile(filepath.Join(dir, "gerenciador.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644); err == nil {
		log.SetOutput(f)
	}
	if err := svc.Run("central-mensagens", servico{}); err != nil {
		log.Printf("erro no serviço: %v", err)
		os.Exit(1)
	}
	return true
}
