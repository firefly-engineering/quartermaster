# lib.mkGuest: the NixOS configuration of a guest of a `vm` environment, built with the pinned
# devbox (ADR 0032, docs/spec.md §3). The worklog builds its devbox installer. That installs a
# system of devbox's own, which takes a few options from this configuration and not the rest: the
# spec lists them.
{ devbox }:
{
  # The environment's `ssh_user`.
  sshUser,
  modules ? [ ],
}:
devbox.lib.mkDevbox {
  # devbox's own choice, nix-pins' NixOS release, not this repo's nixpkgs: that one follows
  # nixpkgs-unstable, which no NixOS test holds back.
  inherit (devbox.inputs) nixpkgs;
  system = "aarch64-linux";
  hypervisor = "tart";
  modules = [
    (
      { lib, pkgs, ... }:
      {
        devbox.user.login = sshUser;
        users.users.${sshUser} = {
          isNormalUser = true;
          extraGroups = [ "wheel" ];
        };

        # As the installed system has it: the worklog enters a project's devshell in a guest.
        nix.settings.experimental-features = [
          "nix-command"
          "flakes"
        ];

        environment.systemPackages = [
          pkgs.git
          pkgs.jujutsu
        ];

        # The partitions devbox's installer makes.
        fileSystems."/" = lib.mkDefault {
          device = "/dev/disk/by-label/nixos";
          fsType = "ext4";
        };
        fileSystems."/boot" = lib.mkDefault {
          device = "/dev/disk/by-label/boot";
          fsType = "vfat";
        };
      }
    )
  ]
  ++ modules;
}
