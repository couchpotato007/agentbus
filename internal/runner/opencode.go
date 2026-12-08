package runner

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// New returns the adapter called name; args are its command (adapter-specific).
func New(name string, args []string) (Adapter, error) {
	switch name {
	case "opencode":
		return NewOpencode(args), nil
	default:
		return nil, fmt.Errorf("unknown adapter %q", name)
	}
}

// Opencode is turn-based: each message is one `opencode run` against the
// worker's own `opencode serve` (loopback, random port, random password),
// so a TUI can attach to the same session (see AttachFile). The first turn
// lets opencode create the session; later turns continue it by the id
// opencode reported. (Made-up ids are sent to the model provider as session
// headers and can be refused there.) The message is passed on stdin, never
// as an argument.
type Opencode struct {
	cmd    []string // e.g. opencode run --auto --model p/m
	events chan Event
	// AttachFile, if set, receives the server URL, password and session as
	// JSON (mode 0600) for `agentbus attach`.
	AttachFile string

	mu       sync.Mutex
	session  string // set from the first turn's output
	cur      *exec.Cmd
	server   *exec.Cmd
	serverIn io.Closer // closing it ends `opencode serve --stdio`
	url      string
	password string
}

// Attach is what `agentbus attach` needs to open a TUI on the session.
type Attach struct {
	URL      string `json:"url"`
	Password string `json:"password"`
	Session  string `json:"session,omitempty"`
}

// AttachName is the file the runner writes next to its socket.
const AttachName = "attach.json"

// serverStartTimeout bounds how long `opencode serve` may take to report its URL.
var serverStartTimeout = 60 * time.Second

// DefaultOpencodeCmd is used when no command is given after "--".
var DefaultOpencodeCmd = []string{"opencode", "run", "--auto"}

func NewOpencode(cmd []string) *Opencode {
	if len(cmd) == 0 {
		cmd = DefaultOpencodeCmd
	}
	return &Opencode{cmd: cmd, events: make(chan Event, 1)}
}

// Start runs `opencode serve --stdio` on loopback with a random port and
// password; it ends when its stdin closes (Stop, or the runner exiting).
func (o *Opencode) Start(ctx context.Context) error {
	pw := make([]byte, 32)
	if _, err := rand.Read(pw); err != nil {
		return err
	}
	o.password = base64.RawURLEncoding.EncodeToString(pw)
	c := exec.Command(o.cmd[0], "serve", "--stdio", "--hostname", "127.0.0.1", "--port", "0") // 0: random; the default 4096 would clash between workers
	c.Env = append(os.Environ(), "OPENCODE_PASSWORD="+o.password)                             // serve drops it from its tools' env
	c.Stderr = os.Stderr
	in, err := c.StdinPipe()
	if err != nil {
		return err
	}
	out, err := c.StdoutPipe()
	if err != nil {
		return err
	}
	if err := c.Start(); err != nil {
		return err
	}
	o.server, o.serverIn = c, in
	urlc := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			var m struct {
				URL string `json:"url"`
			}
			if json.Unmarshal(sc.Bytes(), &m) == nil && m.URL != "" {
				urlc <- m.URL
				break
			}
		}
		io.Copy(os.Stderr, out)
	}()
	select {
	case o.url = <-urlc:
	case <-time.After(serverStartTimeout):
		o.Stop()
		return errors.New("opencode serve did not report its URL")
	case <-ctx.Done():
		o.Stop()
		return ctx.Err()
	}
	return o.writeAttach()
}

// writeAttach replaces the attach file atomically.
func (o *Opencode) writeAttach() error {
	if o.AttachFile == "" {
		return nil
	}
	o.mu.Lock()
	b, err := json.Marshal(Attach{URL: o.url, Password: o.password, Session: o.session})
	o.mu.Unlock()
	if err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(o.AttachFile), "."+AttachName+".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, o.AttachFile)
}

func (o *Opencode) Events() <-chan Event { return o.events }

func (o *Opencode) Send(ctx context.Context, text string) error {
	o.mu.Lock()
	session := o.session
	o.mu.Unlock()
	args := append([]string(nil), o.cmd[1:]...)
	args = append(args, "--server", o.url)
	if session != "" {
		args = append(args, "--session", session)
	}
	args = append(args, "--format", "json")
	c := exec.CommandContext(ctx, o.cmd[0], args...)
	c.Stdin = strings.NewReader(text)
	c.Env = append(os.Environ(), "OPENCODE_PASSWORD="+o.password)
	c.Stderr = os.Stderr
	out, err := c.StdoutPipe()
	if err != nil {
		return err
	}
	if err := c.Start(); err != nil {
		return err
	}
	o.mu.Lock()
	o.cur = c
	o.mu.Unlock()
	go func() {
		// The first turn creates the session: publish it at once, so a TUI
		// (agentbus attach, a pane) can follow the turn while it runs.
		res := parseOpencodeJSON(out, o.learnSession)
		err := c.Wait()
		o.mu.Lock()
		o.cur = nil
		o.mu.Unlock()
		if res.err != nil { // opencode's own error message beats "exit status 1"
			err = res.err
		}
		o.events <- Event{Kind: TurnEnd, Text: res.final, Err: err}
	}()
	return nil
}

// learnSession records the session opencode created and rewrites the
// attach file with it; later reports of a session change nothing.
func (o *Opencode) learnSession(id string) {
	o.mu.Lock()
	learned := o.session == "" && o.server != nil // not after Stop removed the file
	if learned {
		o.session = id
	}
	o.mu.Unlock()
	if learned {
		if err := o.writeAttach(); err != nil {
			fmt.Fprintln(os.Stderr, "agentbus: attach file:", err)
		}
	}
}

func (o *Opencode) Stop() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.cur != nil && o.cur.Process != nil {
		o.cur.Process.Kill()
	}
	if o.server != nil {
		if o.AttachFile != "" {
			os.Remove(o.AttachFile)
		}
		o.serverIn.Close()
		done := make(chan struct{})
		go func() { o.server.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			o.server.Process.Kill()
			<-done
		}
		o.server = nil
	}
	return nil
}

type turnResult struct {
	final   string // text of the last assistant message
	session string // session id opencode reported
	err     error  // reported error
}

// parseOpencodeJSON reads `opencode run --format json` lines.
// onSession, if set, is called once with the session id as soon as a line
// reports it, while the turn is still running.
func parseOpencodeJSON(r io.Reader, onSession func(string)) turnResult {
	var (
		res     turnResult
		lastMsg string
		texts   = map[string]*strings.Builder{}
		errMsg  []string
	)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 16<<20)
	for sc.Scan() {
		var line struct {
			Type      string `json:"type"`
			SessionID string `json:"sessionID"`
			Part      struct {
				MessageID string `json:"messageID"`
				Text      string `json:"text"`
			} `json:"part"`
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(sc.Bytes(), &line) != nil {
			continue
		}
		if res.session == "" && line.SessionID != "" {
			res.session = line.SessionID
			if onSession != nil {
				onSession(res.session)
			}
		}
		switch line.Type {
		case "text":
			b := texts[line.Part.MessageID]
			if b == nil {
				b = &strings.Builder{}
				texts[line.Part.MessageID] = b
			}
			b.WriteString(line.Part.Text)
			lastMsg = line.Part.MessageID
		case "error":
			errMsg = append(errMsg, line.Error.Message)
		}
	}
	if b := texts[lastMsg]; b != nil {
		res.final = b.String()
	}
	res.err = sc.Err()
	if len(errMsg) > 0 {
		res.err = errors.New(strings.Join(errMsg, "; "))
	}
	return res
}
