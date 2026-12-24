{
  description = "fleet-mcp — a guarded, stateless fleet MCP server";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs = { self, nixpkgs }:
    let
      systems = [ "x86_64-linux" "aarch64-linux" "x86_64-darwin" "aarch64-darwin" ];
      version = "0.8.0";

      forAllSystems = f:
        nixpkgs.lib.genAttrs systems (system: f (import nixpkgs { inherit system; }) system);

      src = nixpkgs.lib.cleanSource ./.;
      ldflags = [ "-s" "-w" "-X" "main.version=${version}" ];
    in
    {
      packages = forAllSystems (pkgs: _system:
        let
          fleet-mcp = pkgs.buildGoModule {
            pname = "fleet-mcp";
            inherit version src ldflags;
            vendorHash = null;
            meta = {
              description = "A guarded, stateless fleet MCP server";
              mainProgram = "fleet-mcp";
              license = pkgs.lib.licenses.mit;
              platforms = systems;
            };
          };
        in
        {
          inherit fleet-mcp;
          default = fleet-mcp;
        });

      apps = forAllSystems (pkgs: system: {
        default = {
          type = "app";
          program = "${self.packages.${system}.fleet-mcp}/bin/fleet-mcp";
        };
      });

      checks = forAllSystems (pkgs: _system:
        let
          test = pkgs.buildGoModule {
            pname = "fleet-mcp-tests";
            inherit version src;
            vendorHash = null;
            buildPhase = ''
              runHook preBuild
              runHook postBuild
            '';
            checkPhase = ''
              runHook preCheck
              go test -v ./...
              runHook postCheck
            '';
            installPhase = ''
              runHook preInstall
              mkdir -p $out
              echo ok > $out/ok
              runHook postInstall
            '';
          };
          sanitize = pkgs.runCommand "fleet-mcp-sanitize" {
            buildInputs = [ pkgs.bash pkgs.findutils pkgs.gnugrep ];
          } ''
            cd ${src}
            bash scripts/check-sanitize.sh
            touch $out
          '';
        in
        {
          inherit test sanitize;
          docs = pkgs.runCommand "fleet-mcp-docs-fresh" {
            nativeBuildInputs = [ pkgs.go ];
          } ''
            cp -r ${src} source && chmod -R u+w source && cd source
            export HOME="$TMPDIR" GOCACHE="$TMPDIR/go-cache-docs" GOPATH="$TMPDIR/gopath" CGO_ENABLED=0
            go test -run TestToolsDocsFresh ./...
            touch $out
          '';
          default = test;
        });

      devShells = forAllSystems (pkgs: _system: {
        default = pkgs.mkShell {
          packages = [ pkgs.go pkgs.gopls pkgs.golangci-lint ];
        };
      });

      # Generic reusable NixOS module: no site-specific paths, domains or hosts.
      nixosModules.default = { config, lib, pkgs, ... }:
        let
          cfg = config.services.fleetMcp;
          defaultPackage = self.packages.${pkgs.stdenv.hostPlatform.system}.fleet-mcp;
        in
        {
          options.services.fleetMcp = {
            enable = lib.mkEnableOption "fleet-mcp MCP server";
            package = lib.mkOption {
              type = lib.types.package;
              default = defaultPackage;
              description = "fleet-mcp package to run.";
            };
            user = lib.mkOption {
              type = lib.types.str;
              default = "fleet-mcp";
              description = "System user that runs the service.";
            };
            port = lib.mkOption {
              type = lib.types.port;
              default = 8108;
              description = "Loopback listen port.";
            };
            environmentFile = lib.mkOption {
              type = lib.types.nullOr lib.types.path;
              default = null;
              description = "Environment file with secrets (FLEET_MCP_TOKEN, upstream tokens).";
            };
            environment = lib.mkOption {
              type = lib.types.attrsOf lib.types.str;
              default = { };
              description = "Extra environment variables (control/relay hosts, toolsets, paths).";
            };
          };

          config = lib.mkIf cfg.enable {
            systemd.services.fleet-mcp = {
              description = "fleet-mcp MCP server";
              wantedBy = [ "multi-user.target" ];
              after = [ "network.target" ];
              environment = {
                PORT = toString cfg.port;
              } // cfg.environment;
              serviceConfig = {
                ExecStart = "${cfg.package}/bin/fleet-mcp";
                User = cfg.user;
                Group = cfg.user;
                EnvironmentFile = lib.optional cfg.environmentFile != null cfg.environmentFile;
                Restart = "on-failure";
                RestartSec = 2;
                NoNewPrivileges = true;
                PrivateTmp = true;
                ProtectSystem = "strict";
                ProtectHome = "read-only";
                StateDirectory = "fleet-mcp";
              };
            };
          };
        };
    };
}
