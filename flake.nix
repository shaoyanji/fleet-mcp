{
  description = "fleet-mcp — the nixconfig fleet MCP server (dendritic harness trunk)";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs = { self, nixpkgs }:
    let
      systems = [ "x86_64-linux" "aarch64-linux" ];
      version = "0.6.1";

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
              description = "The nixconfig fleet MCP server";
              mainProgram = "fleet-mcp";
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
        in
        {
          inherit test;
          default = test;
        });

      devShells = forAllSystems (pkgs: _system: {
        default = pkgs.mkShell {
          packages = [ pkgs.go pkgs.gopls ];
        };
      });
    };
}
