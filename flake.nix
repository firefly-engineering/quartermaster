{
  description = "quartermaster: a suite of agent tools, starting with the worklog note and its agent dispatch as an MCP server";

  nixConfig = {
    extra-substituters = [ "https://firefly-toolbox.cachix.org" ];
    extra-trusted-public-keys = [
      "firefly-toolbox.cachix.org-1:4RgCoc0+CS7QhRarG109VmWlnlYi+rQ5JYrCsRP5aK8="
    ];
  };

  inputs = {
    nix-pins.url = "github:firefly-engineering/nix-pins";
    nixpkgs.follows = "nix-pins/nixpkgs";
    toolbox.url = "github:firefly-engineering/toolbox";
    toolbox.inputs.nix-pins.follows = "nix-pins";
    toolbox.inputs.devenv.follows = "";
    # What worklog/internal/vm builds a guest's installer with. Its nixpkgs is nix-pins' stable one.
    devbox.url = "github:firefly-engineering/devbox";
    devbox.inputs.nix-pins.follows = "nix-pins";
  };

  outputs =
    {
      self,
      nixpkgs,
      nix-pins,
      toolbox,
      devbox,
      ...
    }:
    let
      # The systems toolbox builds for; it does not ship x86_64-darwin.
      systems = [
        "x86_64-linux"
        "aarch64-linux"
        "aarch64-darwin"
      ];
      forAllSystems = f: nixpkgs.lib.genAttrs systems f;

      # One go-toolchain version for the shell and the package: the package's Go is read from
      # that version's pin map, so the two cannot disagree. Pick a version whose golangci-lint is
      # built with its own Go minor: toolbox does not enforce that yet, and a mismatch fails lint
      # on Linux (https://github.com/firefly-engineering/toolbox/issues/7).
      goToolchainVersion = "7";
      goToolchainFor = system: toolbox.registry.${system}.go-toolchain.versions.${goToolchainVersion};
      goFor =
        system:
        let
          reg = toolbox.registry.${system};
        in
        reg.go.versions.${reg.go-toolchain.toolbox.components.${goToolchainVersion}.go};
    in
    {
      packages = forAllSystems (
        system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
        in
        rec {
          worklog = pkgs.callPackage ./nix/package.nix { go = goFor system; };
          bosun = pkgs.callPackage ./nix/package.nix {
            go = goFor system;
            pname = "bosun";
          };
          skills = pkgs.callPackage ./nix/skills.nix { inherit (worklog) version; };
          default = worklog;
        }
      );

      overlays.default = final: _: {
        inherit (self.packages.${final.stdenv.hostPlatform.system}) worklog bosun;
      };

      # The builder of a `vm` environment's guest, for the developer's own flake.
      lib.mkGuest = import ./nix/guest.nix { inherit devbox; };

      # The builder of a `container` environment's image, likewise.
      lib.mkContainer = import ./nix/container.nix;

      homeManagerModules.default = {
        imports = [
          (import ./nix/module.nix { inherit (self) packages; })
          (import ./nix/bosun-module.nix { inherit (self) packages; })
        ];
      };

      checks = forAllSystems (
        system:
        import ./nix/checks.nix {
          inherit
            self
            nixpkgs
            devbox
            system
            ;
          inherit (nix-pins.inputs) home-manager;
        }
      );

      formatter = forAllSystems (system: toolbox.packages.${system}.nixfmt-tree);

      devShells = forAllSystems (
        system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
          tb = toolbox.packages.${system};
        in
        {
          default = pkgs.mkShellNoCC {
            packages = [
              (goToolchainFor system)
              tb.just
              # Its treefmt is the flake's formatter (toolbox's nixfmt-tree): `just fmt` calls it.
              tb.nix-toolchain
              tb.vcs-toolchain
            ]
            # What `just test-bare` runs the tests in.
            ++ nixpkgs.lib.optional pkgs.stdenv.hostPlatform.isLinux (pkgs.callPackage ./nix/bare-host.nix { });
          };
        }
      );
    };
}
