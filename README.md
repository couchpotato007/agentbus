# agentbus

A host daemon that lets an orchestrator agent (Claude Code) start, message and
supervise worker agents (opencode, …) that run in jailed-agents / jail.nix
sandboxes, and lets workers ask the orchestrator questions without ever
leaving their sandbox.

```
 host                                   sandboxes (bubblewrap)
 ─────────────────────────────────────  ─────────────────────────────────────
 agentbus serve                         jailed-claude-code
   $XDG_RUNTIME_DIR/agentbus/             /run/agentbus/bus.sock ← orchestrator/
     orchestrator/bus.sock  ◀──────────── agentbus mcp orchestrator (MCP stdio)
     w-1/bus.sock           ◀───┐         Stop hook: agentbus stop-hook
     w-2/bus.sock               │
   <work_root>/T-1-w-1/  (clone) │       opencode-worker   (cwd = T-1-w-1/)
                                 └─────── /run/agentbus/bus.sock ← w-1/
                                          agentbus run -adapter opencode
                                            └ opencode run --session … (per turn)
                                                └ agentbus mcp worker
```

* **Identity is the listener.** Each agent has its own socket in its own
  directory; the daemon knows who is calling from which socket accepted the
  connection. Requests carry no id or token. A sandbox gets only its own
  directory bound at `/run/agentbus`.
* **Protocol:** one JSON request and one JSON response per connection
  (`{"op":…,"args":{…}}` → `{"ok":true,"result":…}`), at most 1 MiB each.
  Unknown fields in `args` are rejected.

## Operations

| op | role | |
|---|---|---|
| `spawn_worker(profile, ticket, task?)` | orchestrator | clone + start the profile's jail; `task` is the first message |
| `send(worker_id, text)` | orchestrator | becomes the worker's next turn |
| `answer(question_id, text)` | orchestrator | delivered as the asking worker's next turn |
| `wait_events(timeout_s)` | orchestrator | long-poll; returns and consumes events |
| `pending(timeout_s?)` | orchestrator | count + one-line summaries, non-consuming; with `timeout_s` it first blocks until an event is queued |
| `list_workers`, `stop_worker(worker_id)` | orchestrator | |
| `ask_orchestrator(question)` | worker | returns a `question_id` at once: end the turn, the answer is the next message |
| `report(status, text)`, `done(summary)` | worker | |
| `next_message(timeout_s)` | worker | used by the runner |

Events: `question`, `progress`, `done`, `exited`, `timeout`, always as data:
`{"seq":3,"from":"w-1","type":"question","id":1,"text":"…"}`.

CLI: `agentbus spawn|send|answer|wait|pending|watch|workers|stop|ask|report|done|next`, plus
`agentbus attach WORKER` (below). It uses
`$AGENTBUS_SOCK` (set in every jail), else the host's orchestrator socket
`$XDG_RUNTIME_DIR/agentbus/orchestrator/bus.sock`, so it works in the devShell as-is.

## Checks on `done`

On `done`, the **daemon** runs the profile's `checks` (argv, no shell, with a
timeout) and `git diff --stat <spawn commit>` plus the list of untracked files,
then emits the `done` event with its own `report`. The worker's summary is
passed along as `text` only. Everything runs through the profile's
`check_wrapper`, a jail without network: the checkout and its `.git/config`
are worker-controlled, so neither tests nor git may run on the host.

Then the daemon bundles the worker's branch in the same jail and fetches the
bundle (plain data, fsck-checked) into the source repo as
`agentbus/<ticket>-<worker>`; the report says so in `imported` (or
`import_error`). Review it there: **never `cd` into a worker checkout on the
host** — its `.git` is worker-controlled, and a git-aware shell prompt would
run git (and e.g. `core.fsmonitor`) in it.

## Cleanup

When a worker exits (or is stopped), the daemon imports any commits made
since its last `done` the same way and then **removes the checkout**. It
keeps the checkout, and says so in the `exited` event, if the worker left
uncommitted changes or the import failed. The log `<checkout>.log` stays.
Worker ids are never reused while a branch of that name is in your repo,
so deleting a merged `agentbus/…` branch is up to you.

## Notifications instead of polling

`agentbus watch 600` blocks until an event is queued, prints the
summary and exits, consuming nothing. The orchestrator MCP server tells
Claude to run it as a background task after spawning workers: Claude Code
reports a finished background task to the session, Claude then calls
`wait_events` and starts the watch again. The Stop hook stays as the
safety net: Claude cannot end its turn while events are queued.

## Watching a worker (`agentbus attach`)

Each opencode worker runs its own `opencode serve` inside its jail
(loopback, random port, random password) and every turn talks to it. On
the host, `agentbus attach w-1` opens opencode's TUI on that session, in
the profile's `attach` jail (`ab.opencodeAttach`: opencode as a client
only, fresh home), never directly on the host. You can watch and also type
into the session. The connection details come from a file the worker can
write, so `attach` accepts only a loopback `http` URL, a plain password
and an opencode session id.

### A pane per worker (`agentbus panes`)

Start `agentbus serve` inside rex or tmux and every worker (of a profile
with `attach`) gets its own pane as soon as its session is up, running
`agentbus attach`; the pane is closed when the worker exits, and all of them
when `serve` stops. A pane you close yourself is not reopened; the worker
keeps running. Started without a terminal (e.g. as a service), `serve` opens
no panes; then run `agentbus panes` on the host in your terminal instead
(not both: each would open its own pane).

Nothing has to be configured for rex and tmux: inside rex (`$REX_BLOCK`) or
tmux (`$TMUX`) it uses the matching preset, `agentbus panes PRESET` picks
one explicitly: `rex` (a tab per worker), `rex-split` (a split next to the
focused block) or `tmux` (a split). The terminal's command is looked up in `PATH`, so the
devShell does not need it. Other terminals: set your own commands in
`mkAgentbus` (they take precedence over detection):

```nix
ab.mkAgentbus {
  profiles = …;
  panes = {
    # "<agentbus> attach <id>" is appended; stdout must name the new pane
    open = [ "wezterm" "cli" "split-pane" "--" ];
    # pane_json = "block_ids.0";   # if open prints JSON: where the id is
    close = [ "wezterm" "cli" "kill-pane" "--pane-id" "{pane}" ];   # optional
  };
}
```

`{worker}` is the worker id (`w-3`), `{pane}` the id open printed. The
commands run with the environment of `agentbus panes` (`REX_SERVER`,
`TMUX`, …), on the host and never from the daemon, so unlike profile
executables they may be a command name or a path outside `/nix/store`.

## Jujutsu

Workers use plain git in their clone; a colocated jj repo works as the
source. Workers start from git's `HEAD`, which in a colocated repo is `@-`:
describe or commit your working copy (`jj commit`) before spawning, or the
worker will not see it. Imported branches show up as bookmarks
(`agentbus/T-1-w-1`) at your next `jj` command; review with
`jj log -r 'trunk()..agentbus/T-1-w-1'` and take them with e.g.
`jj rebase -b agentbus/T-1-w-1 -d main` (or `jj new main agentbus/T-1-w-1`
for a merge), then `jj bookmark delete agentbus/T-1-w-1`.

## Use it in your devShell

Everything comes from your project's flake: the daemon config (profiles,
checks, limits) is compiled into `agentbus`, and the orchestrator gets its MCP
server and Stop hook through command-line flags. There is no config file on
your machine and nothing to copy into the project. agentbus packages no agent:
you build the jails with jailed-agents and decide their packages and permissions.

```nix
{
  inputs = {
    agentbus.url = "github:you/agentbus";             # or path:/…/agentbus
    nixpkgs.follows = "agentbus/nixpkgs";
    jailed-agents.follows = "agentbus/jailed-agents"; # same jail.nix as ab.*JailOptions
  };

  outputs = { nixpkgs, agentbus, jailed-agents, ... }: let
    system = "x86_64-linux";
    pkgs = nixpkgs.legacyPackages.${system};
    ab = agentbus.lib.${system};
    ja = jailed-agents.lib.${system};

    # Worker: a jail with the agentbus runner as entry point. configPaths = []:
    # opencode keeps its state in the jail's private home instead of sharing
    # your ~/.config/opencode read-write (makeJailedOpencode would), so a
    # worker cannot change the config of later workers.
    opencode-worker = ja.makeJailedAgent {
      name = "opencode-worker";
      # set the model: without --model, `opencode run` picks its own default
      pkg = ab.mkOpencodeRunner { args = [ "--auto" "--model" "opencode/big-pickle" ]; };
      configPaths = [ ];
      extraPkgs = [ pkgs.go pkgs.gh pkgs.tea ];   # what the worker may use
      env = {   # the jail's home is empty: commits need an identity
        GIT_AUTHOR_NAME = "agentbus worker";   GIT_AUTHOR_EMAIL = "worker@agentbus.invalid";
        GIT_COMMITTER_NAME = "agentbus worker"; GIT_COMMITTER_EMAIL = "worker@agentbus.invalid";
      };
      extraJailOptions = ab.workerJailOptions
        # existing host logins, read-only, skipped if not set up
        ++ ab.hostReadonly [
          "~/.local/share/opencode/auth.json"
          "~/.config/gh"     # works if gh stores its token in hosts.yml (not the keyring)
          "~/.config/tea"
        ];
      # baseJailOptions = …;       # e.g. without network
    };
  in {
    devShells.${system}.default = pkgs.mkShell {
      packages = [
        # host: `agentbus serve`, with this config compiled in
        (ab.mkAgentbus {
          profiles.opencode = {
            wrapper = opencode-worker;
            attach = ab.opencodeAttach;     # `agentbus attach w-1` opens its TUI
            # run by the daemon in ab.agentbus-check (offline: only what is in the store)
            checks = [ [ "nix" "build" "--no-link" ".#checks.${system}.default" ] ];
          };
          limits = { max_workers = 4; answer_timeout_s = 1800; };
        })

        # orchestrator: your jailed Claude with the bus
        (ja.makeJailedClaudeCode {
          pkg = ab.claudeOrchestrator;               # claude + agentbus MCP + Stop hook
          extraReadwriteDirs = [ "~/.claude" ];
          extraJailOptions = ab.orchestratorJailOptions;
        })
      ];
    };
  };
}
```

Then, in the project root:

```sh
nix develop
agentbus serve &        # host side; start it before Claude (the jail binds its socket dir)
jailed-claude-code
```

and ask Claude, e.g. *"Spawn an opencode worker for ticket T-1: add a --version
flag. Answer its questions and review the done report."* The worker clones
the directory `agentbus serve` runs in to
`$XDG_DATA_HOME/agentbus/work/T-1-w-1` on branch `agentbus/T-1-w-1`; after
`done` that branch is in your repo (`git log -p main..agentbus/T-1-w-1`).

**Logins in the worker.** `hostReadonly` gives the worker your existing gh/tea
logins: they are your tokens with their full scope, and the worker has
network. For anything beyond a test, log those tools in with a dedicated
bot account or a fine-grained token limited to the one repo.

| `ab.…` | |
|---|---|
| `mkAgentbus { profiles, limits, panes }` | `agentbus` with the daemon config compiled in. `profiles.<name> = { wrapper; checks ? []; check_wrapper ? agentbus-check; attach ? none; repo ? dir of serve }`; `panes ? none` (see `agentbus panes`) |
| `workerJailOptions` | `$AGENTBUS_HOST_DIR` (set by the daemon) → `/run/agentbus`, `AGENTBUS_SOCK` |
| `hostReadonly [ paths ]` | read-only binds of host paths (`~` = host home), skipped if missing |
| `orchestratorJailOptions` | `$XDG_RUNTIME_DIR/agentbus/orchestrator` → `/run/agentbus`, `AGENTBUS_SOCK` |
| `opencodeRunner`, `mkOpencodeRunner { opencode, args }` | worker entry: `agentbus run` + opencode with `agentbus mcp worker` registered |
| `claudeOrchestrator`, `mkClaudeOrchestrator { claude }` | Claude Code with `--mcp-config` (agentbus) and `--settings` (Stop hook) |
| `opencodeAttach`, `mkOpencodeAttach { opencode }` | jailed opencode TUI client for `agentbus attach` (`profiles.<n>.attach`) |
| `agentbus-check` | default check jail: no network, nix daemon access (flake inputs must be in the store) |
| `agentbus` | the plain binary (no daemon config) |

Limits (defaults): `max_workers` 8, `max_queue` 256, `max_wait_s` 600,
`answer_timeout_s` 1800, `check_timeout_s` 1800.

## Build (this repo)

```sh
nix flake check   # go test + go vet
nix build         # agentbus with an example opencode profile (packages.opencode-worker)
```

## Troubleshooting

**`agentbus: AGENTBUS_SOCK and XDG_RUNTIME_DIR unset`.** Both variables are unset, so the client cannot resolve a socket path (for example outside a login session). Set `XDG_RUNTIME_DIR` on the host, or use a jail where `AGENTBUS_SOCK` is set.

**Connection refused.** The socket path resolved, but no daemon is listening. Start `agentbus serve` in the project root (before Claude), in the same session so the host uses the same `$XDG_RUNTIME_DIR/agentbus/orchestrator/bus.sock`.

**`serve` says "this agentbus has no daemon config".** You ran the plain `agentbus` binary instead of the one built by `mkAgentbus`. The daemon config (profiles, limits) is compiled into the `mkAgentbus` package (`-X main.configPath=…`); use that package in your devShell and run its `agentbus serve`.

**The jailed Claude was started before `agentbus serve`.** The orchestrator socket directory (`$XDG_RUNTIME_DIR/agentbus/orchestrator`) must exist before the jail starts, because the jail bind-mounts it at `/run/agentbus`. Restarting `serve` is fine: the daemon keeps that directory across restarts and only replaces the socket inside it, so an existing jail mount stays valid. If the directory was missing when the jail started, restart the jail after starting `serve`.

**A `done` report has `checks_failed` because a check needs network.** Checks run through the profile's `check_wrapper` (default `ab.agentbus-check`), a jail with no network. A check can therefore only use what is already in the Nix store (for example, `nix` checks need their flake inputs pinned/fetched beforehand). To diagnose, read the `checks` entries in the report; each entry has `cmd`, `exit`, `timed_out`, and `output` (a tail).

**`import_error` in the `done` report.** After checks, the daemon bundles the worker's branch inside the check jail and fetches that bundle (plain data, fsck-checked) into the source repo as `agentbus/<ticket>-<worker>`. `import_error` means that fetch failed, so the branch was not imported; the report still contains the diff and check results. The worker checkout and its log (`<worktree>.log`) are still on disk, but **do not `cd` into the checkout on the host** — its `.git` is worker-controlled and a git-aware shell or hook could execute code from it.

## Security invariants (and their tests)

| invariant | test |
|---|---|
| no op runs a command or host path from the request; unknown ops/fields rejected | `daemon/TestPolicy`, `TestSpawnRejects` |
| `spawn_worker` takes only configured profiles; executables must be under `/nix/store` | `TestSpawnRejects`, `config/TestLoadAndValidate` |
| checkouts only by the daemon, path/branch from ticket + worker id | `TestSpawnLifecycle` |
| workers cannot `spawn_worker`/`send`/`stop_worker`/… | `TestPolicy`, `TestStopWorker` |
| identity from the listener; spoofed `from` rejected | `TestIdentityFromListener`, `mcp/TestPolicyEnforcedByDaemon` |
| a sandbox reaches only its own socket | `TestSandboxSeesOnlyOwnSocket` (real bwrap; skipped without it) |
| socket dirs 0700, sockets 0600 | `TestPermissions` |
| limits: workers, queue length, 1 MiB messages, 512 KiB texts, long-poll cap, answer and check timeouts | `TestLimits`, `TestOversizeRequest`, `TestSizeLimits`, `TestAnswerTimeout`, `TestDoneRunsChecks` |
| checks and git run in the check jail, worker claims ignored | `TestDoneRunsChecks` |
| checkouts removed only after their commits are imported; uncommitted work kept; no id reuse over an imported branch | `TestRetire`, `TestSpawnLifecycle` |
| `attach` only connects to a loopback server, with validated password and session | `attach/TestCommand` |
| `panes` substitutes only daemon worker ids (`w-N`) and well-formed pane ids into the configured commands | `panes/TestLifecycle`, `TestBadPaneIDRejected` |

Caveats: the worker jail has network by default, and `hostReadonly` logins
are usable from it. All workers share the host's loopback, so their
opencode servers are protected by their password only.
