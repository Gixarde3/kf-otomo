package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
)

// ProtocolVersion is the adapter protocol this runner speaks (docs/reference/protocol/conformance.md).
// An adapter answers hello with the version it implements; a different major number is refused.
const ProtocolVersion = 1

// request is one line the runner writes to an adapter's stdin.
type request struct {
	ID   int64          `json:"id"`
	Cmd  string         `json:"cmd"`
	Args map[string]any `json:"args"`
}

// response is one line an adapter writes to its stdout.
type response struct {
	ID     int64           `json:"id"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result"`
	Error  *AdapterError   `json:"error"`
}

// AdapterError is the error object of a failed command. Code is the server's error code when
// the server refused the request, or one of the adapter-side codes the protocol defines
// (hash_mismatch, join_refused, no_answer, timeout, unsupported, ...).
type AdapterError struct {
	Code    string         `json:"code"`
	Status  int            `json:"status"`
	Message string         `json:"message"`
	Details map[string]any `json:"details"`
}

func (e *AdapterError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("%s (HTTP %d): %s", e.Code, e.Status, e.Message)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// errProtocol marks an adapter that broke the line protocol itself (a non-JSON line, a wrong
// id, a closed stdout). It fails the scenario that was running, whatever it expected.
var errProtocol = errors.New("adapter protocol violation")

// Adapter is one running adapter process: one SDK instance, one install, one player.
type Adapter struct {
	Name    string
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	lines   chan []byte
	readErr chan error
	mu      sync.Mutex
	nextID  int64
	Hello   Hello
	log     io.Writer
}

// Hello is the adapter's answer to hello.
type Hello struct {
	SDK      string   `json:"sdk"`
	Version  string   `json:"version"`
	Protocol int      `json:"protocol"`
	Commands []string `json:"commands"`
}

// Supports reports whether the adapter listed cmd in its hello.
func (a *Adapter) Supports(cmd string) bool {
	for _, c := range a.Hello.Commands {
		if c == cmd {
			return true
		}
	}
	return false
}

// StartAdapter starts argv as an adapter, says hello and returns it. stderr goes to logw.
func StartAdapter(name string, argv []string, logw io.Writer) (*Adapter, error) {
	if len(argv) == 0 {
		return nil, errors.New("no adapter command")
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), "OTOMO_CONFORMANCE_ADAPTER="+name)
	cmd.Stderr = &prefixWriter{w: logw, prefix: "[" + name + " stderr] "}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %v: %w", argv, err)
	}
	a := &Adapter{Name: name, cmd: cmd, stdin: stdin, lines: make(chan []byte, 16), readErr: make(chan error, 1), log: logw}
	go func() {
		r := bufio.NewReaderSize(stdout, 1<<16)
		for {
			line, err := r.ReadBytes('\n')
			if len(line) > 0 {
				a.lines <- line
			}
			if err != nil {
				a.readErr <- err
				close(a.lines)
				return
			}
		}
	}()
	// The first hello may wait for a cold runtime (dotnet JIT, a debug build): allow 60 s.
	raw, aerr, err := a.call("hello", map[string]any{"protocol": ProtocolVersion}, 60*time.Second)
	if err != nil {
		a.Close()
		return nil, err
	}
	if aerr != nil {
		a.Close()
		return nil, fmt.Errorf("hello refused: %v", aerr)
	}
	if err := json.Unmarshal(raw, &a.Hello); err != nil {
		a.Close()
		return nil, fmt.Errorf("%w: hello result: %v", errProtocol, err)
	}
	if a.Hello.Protocol != ProtocolVersion {
		a.Close()
		return nil, fmt.Errorf("adapter speaks protocol %d, the runner %d", a.Hello.Protocol, ProtocolVersion)
	}
	return a, nil
}

// Call sends one command and waits up to timeout for its answer. It returns the raw result on
// success, the adapter's error object on a failed command, or a Go error when the adapter
// broke the protocol or did not answer in time.
func (a *Adapter) Call(cmd string, args map[string]any, timeout time.Duration) (json.RawMessage, *AdapterError, error) {
	return a.call(cmd, args, timeout)
}

func (a *Adapter) call(cmd string, args map[string]any, timeout time.Duration) (json.RawMessage, *AdapterError, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.nextID++
	id := a.nextID
	if args == nil {
		args = map[string]any{}
	}
	line, err := json.Marshal(request{ID: id, Cmd: cmd, Args: args})
	if err != nil {
		return nil, nil, err
	}
	fmt.Fprintf(a.log, "[%s] -> %s\n", a.Name, redact(line))
	if _, err := a.stdin.Write(append(line, '\n')); err != nil {
		return nil, nil, fmt.Errorf("%w: write %s: %v", errProtocol, cmd, err)
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		select {
		case out, ok := <-a.lines:
			if !ok {
				return nil, nil, fmt.Errorf("%w: the adapter closed stdout during %s (%v)", errProtocol, cmd, <-a.readErr)
			}
			fmt.Fprintf(a.log, "[%s] <- %s", a.Name, redact(out))
			var resp response
			if err := json.Unmarshal(out, &resp); err != nil {
				return nil, nil, fmt.Errorf("%w: a stdout line that is not a JSON response: %q", errProtocol, truncate(string(out), 200))
			}
			if resp.ID != id {
				return nil, nil, fmt.Errorf("%w: answer for id %d while waiting for %d", errProtocol, resp.ID, id)
			}
			if resp.OK {
				if len(resp.Result) == 0 {
					resp.Result = json.RawMessage("{}")
				}
				return resp.Result, nil, nil
			}
			if resp.Error == nil || resp.Error.Code == "" {
				return nil, nil, fmt.Errorf("%w: ok=false without error.code", errProtocol)
			}
			return nil, resp.Error, nil
		case <-deadline.C:
			return nil, nil, fmt.Errorf("%s: no answer within %s", cmd, timeout)
		}
	}
}

// Close asks the adapter to exit, then kills it if it has not after a few seconds.
func (a *Adapter) Close() {
	if a == nil || a.cmd == nil || a.cmd.Process == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		_ = a.cmd.Wait()
		close(done)
	}()
	if a.mu.TryLock() {
		line, _ := json.Marshal(request{ID: a.nextID + 1, Cmd: "shutdown", Args: map[string]any{}})
		_, _ = a.stdin.Write(append(line, '\n'))
		a.mu.Unlock()
	}
	_ = a.stdin.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		_ = a.cmd.Process.Kill()
		<-done
	}
}

// prefixWriter prefixes every line written through it.
type prefixWriter struct {
	mu     sync.Mutex
	w      io.Writer
	prefix string
	mid    bool
}

func (p *prefixWriter) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range b {
		if !p.mid {
			_, _ = io.WriteString(p.w, p.prefix)
			p.mid = true
		}
		_, _ = p.w.Write([]byte{c})
		if c == '\n' {
			p.mid = false
		}
	}
	return len(b), nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
