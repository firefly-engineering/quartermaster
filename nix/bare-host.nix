# `bare-host <command>` runs it on this Linux, in this directory, where /usr/bin holds only env and /bin
# only sh, as on NixOS: a test fixture that assumes more fails there (the rule is in `go doc
# ./internal/exectest`). The command sees nothing of the host's but the nix store, /etc, the directory it
# starts in and Go's caches; its PATH is the caller's, of which only what is in the store is left.
# /run/current-system/sw/bin, where NixOS keeps the system's programs, holds coreutils: the worklog looks
# there itself (NixOSPath in worklog/internal/machine), and exectest.Path does not name it.
# It fails, and runs nothing, when it cannot set that up.
{
  writeShellApplication,
  writeShellScript,
  bubblewrap,
  bash,
  coreutils,
  openssh,
}:
let
  # Runs inside, before the command: the two directories hold what they should, and a shell started with no
  # PATH has no default one that finds the tools.
  start = writeShellScript "bare-host-start" ''
    if [ "$(echo /bin/* /usr/bin/*)" != "/bin/sh /usr/bin/env" ]; then
      echo "bare-host: want only /bin/sh and /usr/bin/env, have:" /bin/* /usr/bin/* >&2
      exit 1
    fi
    if found=$(/usr/bin/env -u PATH /bin/sh -c 'command -v cat'); then
      echo "bare-host: /bin/sh with no PATH finds $found" >&2
      exit 1
    fi
    exec "$@"
  '';
in
writeShellApplication {
  name = "bare-host";
  # No runtimeInputs: they would be on the command's PATH. ssh-keygen alone is put there, last: the signing
  # tests skip without it, the dev shell has none, and the host's is out of reach.
  text = ''
    tmp=$(${coreutils}/bin/mktemp -d)
    trap '${coreutils}/bin/rm -rf "$tmp"' EXIT
    gocache=$(go env GOCACHE)
    gomodcache=$(go env GOMODCACHE)
    ${coreutils}/bin/mkdir -p "$tmp/home" "$gocache" "$gomodcache"

    ${bubblewrap}/bin/bwrap \
      --die-with-parent --unshare-pid \
      --proc /proc --dev /dev \
      --ro-bind /nix/store /nix/store \
      --ro-bind /etc /etc \
      --symlink ${bash}/bin/sh /bin/sh \
      --symlink ${coreutils}/bin/env /usr/bin/env \
      --symlink ${coreutils}/bin /run/current-system/sw/bin \
      --symlink ${openssh}/bin/ssh-keygen /signing/ssh-keygen \
      --bind "$tmp" /tmp \
      --bind "$gocache" "$gocache" \
      --bind "$gomodcache" "$gomodcache" \
      --bind "$PWD" "$PWD" \
      --remount-ro / \
      --chdir "$PWD" \
      --setenv HOME /tmp/home \
      --setenv TMPDIR /tmp \
      --setenv GOCACHE "$gocache" \
      --setenv GOMODCACHE "$gomodcache" \
      --setenv PATH "$PATH:/signing" \
      ${start} "$@"
  '';
}
