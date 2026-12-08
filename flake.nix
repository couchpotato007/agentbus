{
  inputs = {
    nixpkgs.url = "github:nixos/nixpkgs/nixos-unstable";
    jailed-agents.url = "github:andersonjoseph/jailed-agents";
    # Reuse the agent packages jailed-agents is pinned to (opencode for the worker jail).
    llm-agents.follows = "jailed-agents/llm-agents";
    flake-parts.url = "github:hercules-ci/flake-parts";
  };

  outputs = inputs: let
    systems = ["x86_64-linux" "aarch64-linux"];
    libFor = system:
      import ./nix/lib.nix {
        pkgs = inputs.nixpkgs.legacyPackages.${system};
        jailed = inputs.jailed-agents.lib.${system};
        defaultOpencode = inputs.llm-agents.packages.${system}.opencode;
        defaultClaude = inputs.llm-agents.packages.${system}.claude-code;
        src = ./.;
      };
  in
    inputs.flake-parts.lib.mkFlake {inherit inputs;} {
      inherit systems;

      # For consuming flakes: inputs.agentbus.lib.${system}.{agentbus, orchestratorJailOptions, mkAgentbus, …}
      flake.lib = inputs.nixpkgs.lib.genAttrs systems libFor;

      perSystem = {
        pkgs,
        system,
        ...
      }: let
        ab = libFor system;

        # Re-runs the build phase with a Go command instead of building the binary.
        goCheck = name: command:
          ab.agentbus.overrideAttrs (old: {
            pname = "agentbus-${name}";
            nativeBuildInputs = old.nativeBuildInputs ++ [pkgs.git];
            doCheck = false;
            buildPhase = command;
            installPhase = "touch $out";
            fixupPhase = ":";
          });
        devTools = [pkgs.go pkgs.gopls pkgs.golangci-lint];
        ja = inputs.jailed-agents.lib.${system};

        # The setup from the README, used for developing agentbus itself.
        # Worker: a jailed-agents jail (network on) with the agentbus runner as
        # entry and the worker socket bound. Nothing of the host is shared
        # read-write: opencode keeps its state in the jail's private home, so
        # workers cannot change each other's (or your) opencode config.
        opencode-worker = ja.makeJailedAgent {
          name = "opencode-worker";
          # Fixed model: without --model, `opencode run` picks its own default.
          pkg = ab.mkOpencodeRunner {args = ["--auto" "--model" "opencode/big-pickle"];};
          configPaths = [];
          extraPkgs = devTools ++ [pkgs.gh pkgs.tea];
          env = {
            CGO_ENABLED = "0"; # no C compiler in the jail
            GH_NO_UPDATE_NOTIFIER = "1"; # gh's config is read-only here
            # the jail's home is empty: commits need an identity
            GIT_AUTHOR_NAME = "agentbus worker";
            GIT_AUTHOR_EMAIL = "worker@agentbus.invalid";
            GIT_COMMITTER_NAME = "agentbus worker";
            GIT_COMMITTER_EMAIL = "worker@agentbus.invalid";
          };
          extraJailOptions =
            ab.workerJailOptions
            # Your existing logins, read-only and only if set up. These are
            # your tokens with their full scope, usable over the network.
            ++ ab.hostReadonly [
              "~/.local/share/opencode/auth.json" # opencode provider logins
              "~/.config/gh" # gh (only if the token is in hosts.yml, not the keyring)
              "~/.config/tea" # tea
            ];
        };

        # Host side: `agentbus serve` with this profile compiled in.
        agentbus-serve = ab.mkAgentbus {
          profiles.opencode = {
            wrapper = opencode-worker;
            attach = ab.opencodeAttach; # `agentbus attach w-1`: TUI on the worker's session
            # Run by the daemon in the offline check jail, never by the worker
            # (whose jail has no nix). Only the Go checks: they need nothing
            # but nixpkgs, whereas `nix flake check` would evaluate every
            # output and fetch inputs that are not in the store.
            checks = [["nix" "build" "--no-link" ".#checks.${system}.go-test" ".#checks.${system}.go-vet"]];
          };
        };
      in {
        packages = {
          default = agentbus-serve;
          inherit (ab) agentbus agentbus-check;
          inherit opencode-worker;
        };

        checks = {
          go-test = goCheck "go-test" "go test ./...";
          go-vet = goCheck "go-vet" "go vet ./...";
        };

        # Start `agentbus serve` in the repo root first, then `jailed-claude-code`.
        devShells.default = pkgs.mkShell {
          packages =
            devTools
            ++ [
              pkgs.bubblewrap
              agentbus-serve
              ab.agentbus-check
              (ja.makeJailedClaudeCode {
                pkg = ab.claudeOrchestrator; # claude + agentbus MCP + Stop hook
                extraPkgs = devTools ++ [ab.agentbus pkgs.jujutsu];
                extraReadwriteDirs = ["~/.claude"];
                env.CGO_ENABLED = "0";
                # Lets the jailed session run `nix build` / `nix flake check` via the daemon.
                enableNix = true;
                extraJailOptions = ab.orchestratorJailOptions;
              })
            ];
        };
      };
    };
}
