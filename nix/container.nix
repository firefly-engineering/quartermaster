# lib.mkContainer: the image that the runs of a `container` environment start in (ADR 0037, docs/spec.md §3), an archive
# that `docker load` takes. The worklog builds it on the machine the runs are on. It holds nix with a store and a database of its own, which
# a project's volume is filled with, and what the scripts of worklog/internal/container/launch.go run.
{
  # The package set of a Linux system: the harness is taken from it, so its config must allow that.
  pkgs,
  # What each container has beside nix, git and jj: the harness, above all.
  packages ? [ ],
  # More lines for nix.conf, a project's caches say.
  nixConf ? "",
}:
let
  inherit (pkgs) lib;
  # As nix's own installer makes them: the daemon, which is root, builds as one of these.
  builders = lib.range 1 16;
  etc = [
    (pkgs.writeTextDir "etc/passwd" ''
      root:x:0:0:root:/root:/bin/sh
      nobody:x:65534:65534:nobody:/var/empty:/bin/sh
      ${lib.concatMapStringsSep "\n" (
        n: "nixbld${toString n}:x:${toString (30000 + n)}:30000:nix build user:/var/empty:/bin/sh"
      ) builders}
    '')
    (pkgs.writeTextDir "etc/group" ''
      root:x:0:
      nobody:x:65534:
      nixbld:x:30000:${lib.concatMapStringsSep "," (n: "nixbld${toString n}") builders}
    '')
    # A build sandbox needs privileges that no container is given. Only root is trusted: the agent is not, by its own daemon.
    (pkgs.writeTextDir "etc/nix/nix.conf" ''
      experimental-features = nix-command flakes
      build-users-group = nixbld
      sandbox = false
      trusted-users = root
      ${nixConf}
    '')
  ];
in
assert lib.assertMsg pkgs.stdenv.hostPlatform.isLinux
  "lib.mkContainer: a container's packages are Linux's: give it the pkgs of x86_64-linux or aarch64-linux";
pkgs.dockerTools.buildLayeredImageWithNixDb {
  # The worklog tags it anew, by the flake reference it was built from, and drops this name, which `docker load` tells it.
  name = "quartermaster-agent";
  tag = "latest";
  contents = [
    pkgs.nix
    pkgs.git
    pkgs.jujutsu
    pkgs.bashInteractive
    pkgs.coreutils
    pkgs.gnugrep
    pkgs.gnused
    pkgs.findutils
    pkgs.gnutar
    pkgs.gzip
    pkgs.util-linux # setpriv
    pkgs.cacert
    pkgs.dockerTools.usrBinEnv
  ]
  ++ etc
  ++ packages;
  extraCommands = ''
    mkdir -p -m 1777 tmp
    mkdir -p -m 0700 root
    mkdir -p run var/empty
  '';
  config.Env = [
    "PATH=/bin"
    "NIX_SSL_CERT_FILE=/etc/ssl/certs/ca-bundle.crt"
  ];
}
