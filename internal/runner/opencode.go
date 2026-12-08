package runner

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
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

// Opencode is turn-based: each message is one `opencode run` that continues
// the same session. The message is passed on stdin, never as an argument.
type Opencode struct {
	cmd     []string // e.g. opencode run --auto --model p/m
	session string
	events  chan Event

	mu  sync.Mutex
	cur *exec.Cmd
}

// DefaultOpencodeCmd is used when no command is given after "--".
var DefaultOpencodeCmd = []string{"opencode", "run", "--auto"}

func NewOpencode(cmd []string) *Opencode {
	if len(cmd) == 0 {
		cmd = DefaultOpencodeCmd
	}
	return &Opencode{cmd: cmd, events: make(chan Event, 1)}
}

func (o *Opencode) Start(context.Context) error {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	// opencode requires session ids to start with "ses"; --session creates it if missing.
	o.session = "ses_agentbus_" + hex.EncodeToString(b)
	return nil
}

func (o *Opencode) Events() <-chan Event { return o.events }

func (o *Opencode) Send(ctx context.Context, text string) error {
	args := append(append([]string(nil), o.cmd[1:]...), "--session", o.session, "--format", "json")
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
		final, perr := parseOpencodeJSON(out)
		err := c.Wait()
		o.mu.Lock()
		o.cur = nil
		o.mu.Unlock()
		if perr != nil { // opencode's own error message beats "exit status 1"
			err = perr
		}
		o.events <- Event{Kind: TurnEnd, Text: final, Err: err}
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

// parseOpencodeJSON reads `opencode run --format json` lines and returns the
// text of the last assistant message, or the reported error.
func parseOpencodeJSON(r io.Reader) (string, error) {
	var (
		lastMsg string
		texts   = map[string]*strings.Builder{}
		errMsg  []string
	)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 16<<20)
	for sc.Scan() {
		var line struct {
			Type string `json:"type"`
			Part struct {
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
	var final string
	if b := texts[lastMsg]; b != nil {
		final = b.String()
	}
	if len(errMsg) > 0 {
		return final, errors.New(strings.Join(errMsg, "; "))
	}
	return final, sc.Err()
}
