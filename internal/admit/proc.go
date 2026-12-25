package admit

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// exitWithdrawn is robosled's exit status after a Withdraw.
const exitWithdrawn = 130

// withdrawGrace is how long a withdrawn child has to end before it is killed.
// A variable so tests can shorten it.
var withdrawGrace = 30 * time.Second

// line is the hold's protocol line.
type line struct {
	Hold       *string `json:"hold"`
	Unbudgeted *string `json:"unbudgeted"`
}

// proc is a request running as a child process.
type proc struct {
	cmd       *exec.Cmd
	stderr    *tail
	log       *slog.Logger
	stdin     io.WriteCloser
	admitted  chan Grant
	done      chan int
	closeOnce sync.Once
}

// StartProc returns a Config.Start that runs `path args...` in the pool's
// environment. The first line on the child's stdout is the grant; the end of
// its stderr is logged when it fails before one. The request ends by Withdraw
// or Close, so that robosled can withdraw its ticket.
func StartProc(log *slog.Logger) func(path string, args []string) (Proc, error) {
	return func(path string, args []string) (Proc, error) { return startProc(log, path, args) }
}

func startProc(log *slog.Logger, path string, args []string) (Proc, error) {
	cmd := exec.Command(path, args...)
	stderr := &tail{}
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &proc{cmd: cmd, stderr: stderr, log: log, stdin: stdin, admitted: make(chan Grant, 1), done: make(chan int, 1)}
	go p.run(stdout)
	return p, nil
}

// run reads the grant, then the rest of stdout, then reaps the child.
func (p *proc) run(stdout io.Reader) {
	r := bufio.NewReader(stdout)
	text, err := r.ReadString('\n')
	granted := false
	if err == nil {
		var g Grant
		if g, granted = parseGrant(text); granted {
			p.admitted <- g
		} else {
			// Not the hold's line: end the hold rather than hold room for a
			// grant nobody can read.
			p.Close()
		}
	}
	close(p.admitted)
	_, _ = io.Copy(io.Discard, r)
	status := -1
	err = p.cmd.Wait()
	var exit *exec.ExitError
	switch {
	case err == nil:
		status = 0
	case errors.As(err, &exit):
		status = exit.ExitCode()
	}
	// Not after a Withdraw, which ends 130, or by the signal itself (-1).
	if !granted && status > 0 && status != exitWithdrawn && len(p.stderr.b) > 0 {
		p.log.Warn("robosled refused a request", slog.Int("status", status), slog.String("stderr", strings.TrimSpace(string(p.stderr.b))))
	}
	p.done <- status
}

// parseGrant reads the protocol line; both fields must be present.
func parseGrant(text string) (Grant, bool) {
	var l line
	if err := json.Unmarshal([]byte(strings.TrimSpace(text)), &l); err != nil {
		return Grant{}, false
	}
	if l.Hold == nil || l.Unbudgeted == nil {
		return Grant{}, false
	}
	return Grant{Hold: *l.Hold, Unbudgeted: *l.Unbudgeted}, true
}

func (p *proc) Admitted() <-chan Grant { return p.admitted }
func (p *proc) Done() <-chan int       { return p.done }

// Withdraw sends SIGINT to robosled, and kills one that ignores it. Once the
// child is reaped neither signals anything. Then it closes stdin, so that a
// child of robosled that waits on it ends too.
func (p *proc) Withdraw() {
	_ = p.cmd.Process.Signal(os.Interrupt)
	time.AfterFunc(withdrawGrace, func() {
		_ = p.cmd.Process.Kill()
		p.Close()
	})
}

// Close closes the hold's stdin.
func (p *proc) Close() { p.closeOnce.Do(func() { _ = p.stdin.Close() }) }

// tail keeps the last KiB written to it.
type tail struct{ b []byte }

func (t *tail) Write(b []byte) (int, error) {
	t.b = append(t.b, b...)
	t.b = t.b[max(len(t.b)-1024, 0):]
	return len(b), nil
}
