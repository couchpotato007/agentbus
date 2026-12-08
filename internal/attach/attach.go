// Package attach opens a jailed TUI on a running worker's opencode session.
//
// The worker's runner writes the server URL, password and session to
// attach.json in its agent directory. That file is worker-controlled, so it
// is validated strictly: a loopback http URL, a plain token as password and an
// opencode session id. The TUI itself runs in the profile's attach jail, never
// directly on the host.
package attach

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"

	"agentbus/internal/runner"
)

var (
	tokenRE   = regexp.MustCompile(`^[A-Za-z0-9_-]{16,256}$`)
	sessionRE = regexp.MustCompile(`^ses[A-Za-z0-9_]{1,128}$`)
)

// FileEnv names the attach file for the attach jail, which binds it
// read-only and takes the password from it: the password itself must not be
// on a command line (bwrap's argv is readable in /proc) or in the host env.
const FileEnv = "AGENTBUS_ATTACH_FILE"

// Command returns argv and the extra environment for the attach wrapper,
// from the attach file in the worker's agent directory.
func Command(wrapper, agentDir string) (argv, env []string, err error) {
	path := filepath.Join(agentDir, runner.AttachName)
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, errors.New("this worker has no attachable session (not an opencode worker, or still starting)")
	}
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	var a runner.Attach
	dec := json.NewDecoder(io.LimitReader(f, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return nil, nil, fmt.Errorf("attach file: %w", err)
	}
	if err := checkURL(a.URL); err != nil {
		return nil, nil, err
	}
	if !tokenRE.MatchString(a.Password) {
		return nil, nil, errors.New("attach file: bad password")
	}
	argv = []string{wrapper, "--server", a.URL}
	if a.Session != "" {
		if !sessionRE.MatchString(a.Session) {
			return nil, nil, errors.New("attach file: bad session id")
		}
		argv = append(argv, "--session", a.Session)
	}
	return argv, []string{FileEnv + "=" + path}, nil
}

// checkURL accepts only http://127.0.0.1:<port> or http://[::1]:<port>.
func checkURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "http" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("attach file: bad url %q", s)
	}
	ip := net.ParseIP(u.Hostname())
	port, err := strconv.Atoi(u.Port())
	if ip == nil || !ip.IsLoopback() || err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("attach file: url %q is not a loopback address", s)
	}
	return nil
}

// Ready reports whether the worker has published a session to attach to.
// Before its first turn the attach file has only the server: a TUI opened
// then would start a new, empty session instead of following the worker's.
func Ready(agentDir string) bool {
	f, err := os.Open(filepath.Join(agentDir, runner.AttachName))
	if err != nil {
		return false
	}
	defer f.Close()
	var a runner.Attach
	if json.NewDecoder(io.LimitReader(f, 4096)).Decode(&a) != nil {
		return false
	}
	return sessionRE.MatchString(a.Session)
}
