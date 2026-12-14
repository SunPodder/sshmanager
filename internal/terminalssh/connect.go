package terminalssh

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"

	"github.com/creack/pty"
	"golang.org/x/term"
	"sshmanager/internal/config"
)

func Connect(server config.Server) error {
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return errors.New("connect requires an interactive terminal")
	}
	host := config.Endpoint(server)
	if host == "" || server.User == "" {
		return errors.New("server entry requires host/IP and user")
	}
	port := server.Port
	if port == 0 {
		port = 22
	}
	stdinFD := int(os.Stdin.Fd())
	size, err := pty.GetsizeFull(os.Stdin)
	if err != nil {
		return err
	}
	cmd := exec.Command("ssh", "-tt", "-p", fmt.Sprint(port), "-o", "NumberOfPasswordPrompts=1", server.User+"@"+host)
	ptmx, err := pty.StartWithSize(cmd, size)
	if err != nil {
		return err
	}
	defer ptmx.Close()
	fd, err := term.MakeRaw(stdinFD)
	if err != nil {
		_ = cmd.Process.Kill()
		return err
	}
	defer term.Restore(stdinFD, fd)
	resizeSignals := make(chan os.Signal, 1)
	signal.Notify(resizeSignals, os.Signal(syscall.SIGWINCH))
	defer signal.Stop(resizeSignals)
	resizeDone := make(chan struct{})
	defer close(resizeDone)
	go func() {
		for {
			select {
			case <-resizeDone:
				return
			case <-resizeSignals:
				if size, err := pty.GetsizeFull(os.Stdin); err == nil {
					_ = pty.Setsize(ptmx, size)
				}
			}
		}
	}()
	var once sync.Once
	passwordSent := false
	outputDone := make(chan struct{})
	go func() {
		defer close(outputDone)
		_, _ = io.Copy(&promptWriter{dst: ptmx, password: server.Password, sent: &passwordSent, once: &once}, ptmx)
	}()
	inputDone := make(chan error, 1)
	go func() { _, e := io.Copy(ptmx, os.Stdin); inputDone <- e }()
	waitErr := cmd.Wait()
	_ = ptmx.Close()
	inputErr := <-inputDone
	<-outputDone
	if inputErr != nil && !errors.Is(inputErr, os.ErrClosed) {
		return inputErr
	}
	return waitErr
}

type promptWriter struct {
	dst      io.Writer
	password string
	sent     *bool
	once     *sync.Once
	pending  string
}

func (w *promptWriter) Write(p []byte) (int, error) {
	text := string(p)
	if !*w.sent && strings.Contains(strings.ToLower(w.pending+text), "password:") {
		w.once.Do(func() { _, _ = io.WriteString(w.dst, w.password+"\n"); *w.sent = true })
	}
	if !*w.sent {
		w.pending += text
		if len(w.pending) > 32 {
			w.pending = w.pending[len(w.pending)-32:]
		}
	}
	return os.Stdout.Write(p)
}
