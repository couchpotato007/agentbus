# What a consuming flake uses (inputs.agentbus.lib.${system}):
#
#   agentbus                  the binary (put it into jails via extraPkgs)
#   mkAgentbus { profiles, limits, panes ? null }
#                             agentbus with a daemon config baked in: run `agentbus serve`
#   orchestratorJailOptions   for your jailed Claude: orchestrator socket dir → /run/agentbus
#   workerJailOptions         for a worker jail: $AGENTBUS_HOST_DIR → /run/agentbus
#   hostReadonly [ paths ]    jail options: bind host paths read-only, only if they exist
#   claudeOrchestrator, mkClaudeOrchestrator { claude }
#                             pkg for your jailed Claude: agentbus MCP + Stop hook via flags
#   opencodeRunner, mkOpencodeRunner { opencode, args }
#                             entry for a worker jail: drives opencode turn by turn
#   agentbus-check            default check jail (no network)
#   opencodeAttach, mkOpencodeAttach { opencode }
#                             jailed opencode TUI for `agentbus attach` (profiles.<n>.attach)
#
# The worker jails themselves are yours, e.g. jailed-agents' makeJailedOpencode
# with pkg = opencodeRunner: you choose packages and permissions.
{
  pkgs,
  jailed, # jailed-agents.lib.${system}
  defaultOpencode, # default for mkOpencodeRunner
  defaultClaude, # default for mkClaudeOrchestrator
  src,
}: let
  inherit (pkgs) lib;
  jc = jailed.internals.jail.combinators;

  agentbus = pkgs.buildGoModule {
    pname = "agentbus";
    version = "0.1.0";
    inherit src;
    # Third-party modules are vendored in ./vendor.
    vendorHash = null;
    subPackages = ["cmd/agentbus"];
    # The daemon clones worker checkouts with a pinned git, not whatever is on PATH.
    ldflags = ["-X agentbus/internal/workspace.gitBin=${pkgs.git}/bin/git"];
    nativeCheckInputs = [pkgs.git];
    meta.mainProgram = "agentbus";
  };

  # Binds one agent's socket directory (never its parent) at /run/agentbus.
  # `dir` is a shell expression, evaluated on the host when the jail starts.
  busPerms = dir:
    with jc; [
      (rw-bind (noescape "\"${dir}\"") "/run/agentbus")
      (set-env "AGENTBUS_SOCK" "/run/agentbus/bus.sock")
    ];

  # Runs inside a worker jail: `agentbus run` feeds each message to one
  # `opencode run --session … --format json` turn; opencode reaches the bus
  # through `agentbus mcp worker`. `args` go to every `opencode run` (e.g. --model).
  mkOpencodeRunner = {
    opencode ? defaultOpencode,
    args ? ["--auto"],
  }:
    pkgs.writeShellApplication {
      name = "agentbus-opencode-runner";
      runtimeInputs = [agentbus opencode];
      text = ''
        export OPENCODE_CONFIG_CONTENT=${lib.escapeShellArg (builtins.toJSON {
          mcp.agentbus = {
            type = "local";
            command = ["agentbus" "mcp" "worker"];
            environment.AGENTBUS_SOCK = "/run/agentbus/bus.sock";
          };
        })}
        exec agentbus run -adapter opencode -- opencode run ${lib.escapeShellArgs args}
      '';
    };

  # Runs its arguments with cwd = the checkout, without network; the daemon
  # runs profile checks and git through it. enableNix allows `nix flake check`
  # (flake inputs must already be in the store).
  agentbus-check = jailed.makeJailedAgent {
    name = "agentbus-check";
    pkg = pkgs.writeShellApplication {
      name = "agentbus-check-entry";
      text = ''exec "$@"'';
    };
    configPaths = [];
    enableNix = true;
    baseJailOptions = with jc; [time-zone no-new-session];
  };

  # The TUI `agentbus attach WORKER` opens on a worker's opencode session:
  # opencode as a client only (--server URL --session ID, checked by agentbus),
  # with a fresh home and network for the loopback connection. The session's
  # tools still run in the worker's jail, not here. The password is read
  # inside the jail from the worker's attach file (bound read-only), so it
  # never appears on a command line.
  mkOpencodeAttach = {opencode ? defaultOpencode}:
    jailed.makeJailedAgent {
      name = "agentbus-attach";
      pkg = pkgs.writeShellApplication {
        name = "agentbus-attach-entry";
        runtimeInputs = [opencode pkgs.jq];
        text = ''
          OPENCODE_PASSWORD=$(jq -er .password /run/agentbus/attach.json)
          export OPENCODE_PASSWORD
          exec opencode "$@"
        '';
      };
      configPaths = [];
      extraJailOptions = [
        (jc.ro-bind (jc.noescape "\"$AGENTBUS_ATTACH_FILE\"") "/run/agentbus/attach.json")
      ];
    };

  # agentbus with the daemon config compiled in (no flag, env var or file
  # from the user: `agentbus serve` behaves the same on every machine).
  # profiles.<name> = { wrapper (drv); check_wrapper ? agentbus-check; checks ? [];
  #                     attach ? none (e.g. opencodeAttach); repo ? dir `serve` runs in }
  # panes ? none: only for terminals without a built-in preset (rex and tmux
  #   need nothing). `agentbus panes` opens a pane per worker running
  #   `agentbus attach <id>` and closes it when the worker is gone.
  #   { open = argv (attach command appended, prints pane id); close ? argv;
  #   pane_json ? dotted path when open prints JSON }. {worker} = worker id,
  #   {pane} = pane id; argv[0] a command name (PATH) or absolute path.
  mkAgentbus = {
    profiles,
    limits ? {},
    panes ? null,
  }: let
    config = pkgs.writeText "agentbus.json" (builtins.toJSON ({
        profiles = lib.mapAttrs (_: p:
          {
            wrapper = lib.getExe p.wrapper;
            check_wrapper = lib.getExe (p.check_wrapper or agentbus-check);
            checks = p.checks or [];
          }
          // lib.optionalAttrs (p ? repo) {inherit (p) repo;}
          // lib.optionalAttrs (p ? attach) {attach = lib.getExe p.attach;})
        profiles;
      }
      // lib.optionalAttrs (limits != {}) {inherit limits;}
      // lib.optionalAttrs (panes != null) {
        panes =
          {open = map toString panes.open;}
          // lib.optionalAttrs (panes ? close) {close = map toString panes.close;}
          // lib.optionalAttrs (panes ? pane_json) {inherit (panes) pane_json;};
      }));
  in
    agentbus.overrideAttrs (old: {
      ldflags = old.ldflags ++ ["-X main.configPath=${config}"];
      doCheck = false; # same code as `agentbus`, whose tests already ran
      passthru = (old.passthru or {}) // {inherit config;};
    });

  # Claude Code for the orchestrator jail: the agentbus MCP server and the
  # Stop hook are passed as flags, so the project needs no .mcp.json or
  # .claude/settings.json for them. Use as makeJailedClaudeCode's `pkg`.
  mkClaudeOrchestrator = {claude ? defaultClaude}: let
    ab = lib.getExe agentbus;
    mcp = pkgs.writeText "agentbus-mcp.json" (builtins.toJSON {
      mcpServers.agentbus = {
        command = ab;
        args = ["mcp" "orchestrator"];
        timeout = 900000; # ms; wait_events long-polls
      };
    });
    settings = pkgs.writeText "agentbus-settings.json" (builtins.toJSON {
      hooks.Stop = [
        {
          hooks = [
            {
              type = "command";
              command = "${ab} stop-hook";
              timeout = 10;
            }
          ];
        }
      ];
    });
  in
    pkgs.writeShellApplication {
      name = "claude";
      # agentbus on PATH for `agentbus watch` (notification without polling)
      runtimeInputs = [agentbus];
      text = ''exec ${lib.getExe claude} --mcp-config ${mcp} --settings ${settings} "$@"'';
    };
in {
  inherit agentbus mkAgentbus mkOpencodeRunner mkClaudeOrchestrator mkOpencodeAttach agentbus-check;
  opencodeAttach = mkOpencodeAttach {};
  opencodeRunner = mkOpencodeRunner {};
  claudeOrchestrator = mkClaudeOrchestrator {};
  orchestratorJailOptions = busPerms "$XDG_RUNTIME_DIR/agentbus/orchestrator";
  workerJailOptions = busPerms "$AGENTBUS_HOST_DIR";
  # Read-only binds of host paths, skipped if missing (bwrap --ro-bind-try),
  # e.g. existing gh/tea logins. `~` is the host home.
  hostReadonly = map (p: jc.try-readonly (jc.noescape p));
}
