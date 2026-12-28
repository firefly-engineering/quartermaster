# lib.mkGuest: the NixOS configuration of a guest of a `vm` environment, built with the pinned
# devbox (ADR 0032, docs/spec.md §3). The worklog builds its devbox installer, which installs a
# small system of devbox's own, and then switches that to the system of this whole configuration.
{
  devbox,
  # What reads the environment; the flake check `guest` gives one of its own, as it evaluates purely.
  getEnv ? builtins.getEnv,
}:
let
  names = builtins.fromJSON (builtins.readFile ../worklog/internal/vm/devbox.json);
  # The path of the environment's public key: the variable the installer reads too, which the worklog
  # sets, and `""` in a pure evaluation.
  publicKey = getEnv names.parentPublicKeyVar;
in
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
      {
        config,
        lib,
        pkgs,
        ...
      }:
      {
        devbox.user.login = sshUser;
        users.users.${sshUser} = {
          isNormalUser = true;
          extraGroups = [ "wheel" ];
          # Without it the worklog is locked out once the guest is switched to this configuration.
          openssh.authorizedKeys.keys = lib.optional (publicKey != "") (lib.fileContents publicKey);
        };

        # The key is the only way in. The installer gives the user and root a password, which a system
        # with mutable users would keep; with these, an account with none configured is locked.
        users.mutableUsers = false;
        # Else NixOS refuses to evaluate the guest where the variable is not set.
        users.allowNoPasswordLogin = publicKey == "";
        services.openssh.settings = {
          PasswordAuthentication = false;
          KbdInteractiveAuthentication = false;
          PermitRootLogin = "no";
        };

        # The worklog keeps no base without it. devbox has it as a default, which is not ours to rely on.
        security.sudo.wheelNeedsPassword = false;

        # As the installer's system has it, so that a guest gets its address the same way in both.
        networking.networkmanager.enable = lib.mkDefault true;

        # The worklog enters a project's devshell in a guest, from the caches the installer used.
        nix.settings = {
          experimental-features = [
            "nix-command"
            "flakes"
          ];
          inherit (config.devbox.nix) substituters;
          trusted-public-keys = config.devbox.nix.trustedPublicKeys;
        };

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
