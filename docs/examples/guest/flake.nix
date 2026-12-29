# The guest of a `vm` environment (docs/spec.md §3), whose `base` is `<this flake>#agent`.
# The flake check `guest` evaluates this file against the quartermaster it is in.
{
  inputs.quartermaster.url = "github:firefly-engineering/quartermaster";
  # For claude-code alone, which must be new enough to report its status (docs/spec.md §3): devbox's
  # nixpkgs is a stable release, whose own lags. Lock it on its own, not by `follows`:
  # `nix flake update nixpkgs-unstable` takes a newer one.
  inputs.nixpkgs-unstable.url = "github:NixOS/nixpkgs/nixpkgs-unstable";

  outputs =
    { quartermaster, nixpkgs-unstable, ... }:
    {
      nixosConfigurations.agent = quartermaster.lib.mkGuest {
        sshUser = "devbox"; # the environment's `ssh_user`
        modules = [
          {
            networking.hostName = "agent";
            system.stateVersion = "26.05";
          }
          # The harness that agents run in the guest: the worklog installs none.
          (
            { lib, pkgs, ... }:
            let
              unstable = import nixpkgs-unstable {
                inherit (pkgs.stdenv.hostPlatform) system;
                config.allowUnfreePredicate = pkg: lib.getName pkg == "claude-code";
                overlays = [ ]; # left out, an impure build, as the worklog's is, applies the developer's own
              };
            in
            {
              environment.systemPackages = [ unstable.claude-code ];
            }
          )
        ];
      };
    };
}
