# The image of a `container` environment (docs/spec.md §3), whose `base` is `<this flake>#agent`.
# The flake check `container` evaluates this file against the quartermaster it is in.
{
  inputs.quartermaster.url = "github:firefly-engineering/quartermaster";
  # Lock it on its own, not by `follows`: `nix flake update nixpkgs` takes a newer claude-code.
  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";

  outputs =
    { quartermaster, nixpkgs, ... }:
    {
      packages = nixpkgs.lib.genAttrs [ "x86_64-linux" "aarch64-linux" ] (
        system:
        let
          pkgs = import nixpkgs {
            inherit system;
            config.allowUnfreePredicate = pkg: nixpkgs.lib.getName pkg == "claude-code";
            overlays = [ ]; # left out, an impure build applies the developer's own
          };
        in
        {
          agent = quartermaster.lib.mkContainer {
            inherit pkgs;
            # The harness that agents run in the container: the worklog installs none.
            packages = [ pkgs.claude-code ];
          };
        }
      );
    };
}
