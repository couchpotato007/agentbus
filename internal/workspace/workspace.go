// Package workspace creates per-worker checkouts. Only the daemon calls it;
// paths derive deterministically from ticket and worker id.
//
// A checkout is a standalone clone, not a git worktree: a worktree needs the
// source repo's .git writable, which would let a worker plant hooks or config
// that later run on the host.
package workspace

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// gitBin is the git the daemon runs; the Nix build pins it via -ldflags -X.
var gitBin = "git"

var ticketRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidTicket reports whether ticket is safe as a path and branch component.
func ValidTicket(ticket string) error {
	if !ticketRE.MatchString(ticket) || strings.Contains(ticket, "..") || strings.HasSuffix(ticket, ".lock") {
		return fmt.Errorf("invalid ticket %q (want %s, no '..', no .lock suffix)", ticket, ticketRE)
	}
	return nil
}

// Name is the checkout's directory name and branch suffix.
func Name(ticket, workerID string) string { return ticket + "-" + workerID }

// Dir is the checkout path for ticket and worker.
func Dir(root, ticket, workerID string) string { return filepath.Join(root, Name(ticket, workerID)) }

// Branch is the branch the worker commits to.
func Branch(ticket, workerID string) string { return "agentbus/" + Name(ticket, workerID) }

type Checkout struct {
	Dir    string
	Branch string
	Base   string // commit the branch starts from; checks diff against it
}

// Create clones repo into Dir(root, ticket, workerID) on a fresh Branch.
// It fails if the directory already exists. The clone is fresh and its
// config comes from the trusted source repo, so running git here is safe.
func Create(ctx context.Context, repo, root, ticket, workerID string) (Checkout, error) {
	if err := ValidTicket(ticket); err != nil {
		return Checkout{}, err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return Checkout{}, err
	}
	c := Checkout{Dir: Dir(root, ticket, workerID), Branch: Branch(ticket, workerID)}
	if _, err := os.Lstat(c.Dir); err == nil {
		return Checkout{}, fmt.Errorf("checkout %s already exists", c.Dir)
	}
	_, err := git(ctx, "", "clone", "--quiet", "--no-hardlinks", "--", repo, c.Dir)
	if err == nil {
		_, err = git(ctx, c.Dir, "checkout", "--quiet", "-b", c.Branch)
	}
	if err == nil {
		c.Base, err = git(ctx, c.Dir, "rev-parse", "--verify", "HEAD")
	}
	if err != nil {
		os.RemoveAll(c.Dir)
		return Checkout{}, err
	}
	return c, nil
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	op := args[0]
	if dir != "" {
		args = append([]string{"-C", dir}, args...)
	}
	out, err := exec.CommandContext(ctx, gitBin, args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %v: %s", op, err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// Import fetches branch from bundle into repo as the same branch name,
// replacing an earlier import. Objects are fsck-checked; the source repo is
// trusted, so running git in it is fine.
func Import(ctx context.Context, repo, bundle, branch string) error {
	ref := "refs/heads/" + branch
	_, err := git(ctx, repo, "-c", "transfer.fsckObjects=true", "fetch", "--quiet", "--no-tags",
		"--no-write-fetch-head", "--", bundle, "+"+ref+":"+ref)
	return err
}

// BranchExists reports whether repo (the trusted source repo) has branch.
func BranchExists(ctx context.Context, repo, branch string) bool {
	_, err := git(ctx, repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	return err == nil
}
