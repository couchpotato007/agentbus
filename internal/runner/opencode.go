package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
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

// Opencode is turn-based: each message is one `opencode run`. The first turn
// lets opencode create the session; later turns continue it by the id
// opencode reported. (Made-up ids are sent to the model provider as session
// headers and can be refused there.) The message is passed on stdin, never
// as an argument.
type Opencode struct {
	cmd    []string // e.g. opencode run --auto --model p/m
	events chan Event

	mu      sync.Mutex
	session string // set from the first turn's output
	cur     *exec.Cmd
}

// DefaultOpencodeCmd is used when no command is given after "--".
var DefaultOpencodeCmd = []string{"opencode", "run", "--auto"}

func NewOpencode(cmd []string) *Opencode {
	if len(cmd) == 0 {
		cmd = DefaultOpencodeCmd
	}
	return &Opencode{cmd: cmd, events: make(chan Event, 1)}
}

func (o *Opencode) Start(context.Context) error { return nil }

func (o *Opencode) Events() <-chan Event { return o.events }

func (o *Opencode) Send(ctx context.Context, text string) error {
	o.mu.Lock()
	session := o.session
	o.mu.Unlock()
	args := append([]string(nil), o.cmd[1:]...)
	if session != "" {
		args = append(args, "--session", session)
	}
	args = append(args, "--format", "json")
	c := exec.CommandContext(ctx, o.cmd[0], args...)
	c.Stdin = strings.NewReader(text)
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
		res := parseOpencodeJSON(out)
		err := c.Wait()
		o.mu.Lock()
		o.cur = nil
		if o.session == "" && res.session != "" {
			o.session = res.session
		}
		o.mu.Unlock()
		if res.err != nil { // opencode's own error message beats "exit status 1"
			err = res.err
		}
		o.events <- Event{Kind: TurnEnd, Text: res.final, Err: err}
	}()
	return nil
}

func (o *Opencode) Stop() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.cur != nil && o.cur.Process != nil {
		return o.cur.Process.Kill()
	}
	return nil
}

type turnResult struct {
	final   string // text of the last assistant message
	session string // session id opencode reported
	err     error  // reported error
}

// parseOpencodeJSON reads `opencode run --format json` lines.
func parseOpencodeJSON(r io.Reader) turnResult {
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
