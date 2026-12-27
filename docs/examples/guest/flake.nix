# The guest of a `vm` environment (docs/spec.md §3), whose `base` is `<this flake>#agent`.
# The flake check `guest` evaluates this file against the quartermaster it is in.
{
  inputs.quartermaster.url = "github:firefly-engineering/quartermaster";

  outputs =
    { quartermaster, ... }:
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
            {
              environment.systemPackages = [ pkgs.claude-code ];
              nixpkgs.config.allowUnfreePredicate = pkg: lib.getName pkg == "claude-code";
            }
          )
        ];
      };
    };
}
