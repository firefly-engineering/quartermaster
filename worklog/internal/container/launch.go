package container

import (
	"fmt"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
)

// Where things are inside a container. The volume is mounted at StoreTarget, over the image's own store, which it was
// filled with.
const (
	StoreTarget = "/nix"
	// Root is who a container's launch starts as, to start the nix daemon. The agent never is: Launch leaves root.
	Root = "0:0"

	trunkArchive = "/trunk.tar.gz"
	lastStore    = "/last" // the root of the store in the project's last volume
	// kept is the worklog's own directory in the volume, which only root writes: the devshell as a script to source, and
	// the profile that keeps what it names from a garbage collection.
	kept     = "/nix/var/nix/quartermaster"
	devshell = kept + "/devshell.sh"
)

// Refusal starts the line that Launch writes when it starts no agent.
const Refusal = "worklog: refused: "

// evaluation is nix's option for evaluating a devshell. devenv can find its directory only impurely.
func evaluation(impure bool) string {
	if impure {
		return "--no-pure-eval"
	}
	return "--pure-eval"
}

// prepareScript fills the volume at /nix, given evaluation's option, and writes the name of each program in the devshell
// on its standard output. It runs as root on the store itself, with no daemon, as nothing else has the volume.
//
// The image's own store paths get a root each, as an agent may collect garbage. The store of the project's last volume is
// read as a cache: nix takes from it what the new devshell needs and no more.
const prepareScript = `set -eu
mkdir -p ` + kept + ` /nix/var/nix/gcroots/quartermaster
for p in /nix/store/*-*; do
	case $p in (*.drv|*.lock) ;; (*) ln -sfn "$p" "/nix/var/nix/gcroots/quartermaster/${p##*/}" ;; esac
done
if [ -d ` + lastStore + `/nix/store ]; then
	export NIX_CONFIG="extra-substituters = local?root=` + lastStore + `&trusted=true"
fi
unset NIX_REMOTE
nix print-dev-env --quiet "$1" --profile ` + kept + `/profile "tarball+file://` + trunkArchive + `" >` + devshell + `.new
mv -f ` + devshell + `.new ` + devshell + `
exec bash -c '. "$0" >&2; IFS=:; for d in $PATH; do for f in "$d"/*; do [ -f "$f" ] && [ -x "$f" ] && printf "%s\n" "${f##*/}"; done; done; true' ` + devshell + `
`

// versionScript prints a program's version inside a container, or exits with machine.ExitMissing
// when the program is not on PATH there.
var versionScript = fmt.Sprintf(`command -v "$1" >/dev/null 2>&1 || exit %d; exec "$@"`, machine.ExitMissing)

// volumeVersionScript enters the volume's devshell in bash (as nix print-dev-env writes bash)
// and prints a program's version, or exits with machine.ExitMissing when the program is not on PATH there.
var volumeVersionScript = fmt.Sprintf(`exec bash -c '. "$0" >/dev/null 2>&1; command -v "$1" >/dev/null 2>&1 || exit %d; exec "$@"' %s "$@"`, machine.ExitMissing, devshell)

// evaluationWait bounds, in seconds, the evaluation of a devshell at a launch: less than the worklog's patience with an
// agent that is starting.
const evaluationWait = "15"

// Launch is the script a run's container starts, as root: it starts a nix daemon of the container's own, then becomes
// program, with the arguments the script is given, in the project's devshell and in dir, as the user that dir belongs to
// and with no privilege left.
//
// The daemon's socket is in the container and not in the volume, which other runs of the project may have mounted. What
// nix fetches goes through playpen's proxy too, whose variables curl and nix's builders read in lower case, with a copy of the
// certificates playpen names that the build users can read. The daemon has a home and a temporary directory of root's: in the
// agent's it would leave files that the agent cannot write. The devshell sets variables of its own, so these are set after it.
//
// The devshell is evaluated again in dir. The volume is made anew for another flake.lock alone, and the flake's own files
// may have changed since; one that evaluates impurely also names the directory it was evaluated in. It is used as it was
// prepared, and the pane says so, when the checkout's own flake does not evaluate, or takes longer than evaluationWait.
//
// playpen's proxy listens on the machine, where a firewall may drop what comes from a container: no agent is started
// that could reach nothing.
func Launch(program, dir string, impure bool) []byte {
	var b strings.Builder
	b.WriteString(`#!/bin/sh
# Written by the worklog at each launch of an agent in a container.
refuse() { printf '` + Refusal + `%s\n' "$1"; exit 1; }
dir=` + machine.Quote(dir) + `
uid=$(stat -c %u "$dir") && gid=$(stat -c %g "$dir") || refuse 'its checkout is not there'
[ "$uid" != 0 ] || refuse 'its checkout belongs to root, and no agent runs as root'
[ -r ` + devshell + ` ] || refuse 'its volume holds no devshell: prepare it again'
known=
while IFS=: read -r _ _ id _; do [ "$id" != "$uid" ] || known=1; done </etc/passwd
if [ -z "$known" ]; then
	# Written anew, as the image's may be a link into its store.
	{ cat /etc/passwd; echo "agent:x:$uid:$gid::${HOME:-/}:/bin/sh"; } >/etc/passwd.new && mv -f /etc/passwd.new /etc/passwd || refuse 'its user cannot be made'
fi
mkdir -p /run/quartermaster && cat "$SSL_CERT_FILE" >/run/quartermaster/ca.pem || refuse 'the nix daemon has nowhere for its socket and certificates'
proxy=${HTTPS_PROXY#*://} proxy=${proxy##*@} proxy=${proxy%%/*}
timeout 5 bash -c 'exec 3<>"/dev/tcp/$0/$1"' "${proxy%:*}" "${proxy##*:}" 2>/dev/null ||
	refuse "playpen's proxy, its one way out, does not answer at $proxy: a firewall on the machine may drop what its containers send to it"
export https_proxy="$HTTPS_PROXY" NIX_SSL_CERT_FILE=/run/quartermaster/ca.pem
export NIX_DAEMON_SOCKET_PATH=/run/quartermaster/nix.socket NIX_REMOTE=daemon
env -u NIX_REMOTE -u XDG_CACHE_HOME -u XDG_CONFIG_HOME -u XDG_STATE_HOME HOME=/root TMPDIR=/tmp nix-daemon </dev/null >/run/quartermaster/nix.log 2>&1 &
tries=0
until [ -S "$NIX_DAEMON_SOCKET_PATH" ]; do
	tries=$((tries + 1))
	[ $tries -le 100 ] || refuse 'its nix daemon did not start'
	sleep 0.1
done
cd "$dir" || refuse 'its checkout is gone'
exec setpriv --reuid "$uid" --regid "$gid" --clear-groups --inh-caps=-all -- bash -c '
shell=` + devshell + `
own=$TMPDIR/devshell.sh
if timeout ` + evaluationWait + ` nix print-dev-env --quiet ` + evaluation(impure) + ` . >"$own" 2>/dev/null; then
	shell=$own
else
	echo "worklog: the devshell is the one its volume was made with: that of the checkout was not ready in ` + evaluationWait + ` seconds, or does not evaluate"
fi
cert=$NIX_SSL_CERT_FILE
. "$shell"
export NIX_SSL_CERT_FILE=$cert NIX_REMOTE=daemon
program=$1; shift
command -v "$program" >/dev/null || { echo "` + Refusal + `its harness $program is not in the container"; exit 1; }
exec "$program" "$@"
' bash ` + machine.Quote(program) + ` "$@"
`)
	return []byte(b.String())
}
