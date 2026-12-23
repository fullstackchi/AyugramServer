#!/bin/bash
# Checks the server on the Linux computer where it shall run. Nothing is
# compiled, so 1 GB of memory is enough. It never contacts Telegram: the tests
# use a fake one, and the finished program is not logged in.
#
#   sudo linux-check/linux-check.sh              the tests and the program
#   sudo linux-check/linux-check.sh <image>      and this Docker image
#
# It is part of linux-check-<processor>.tar.gz, which tools/build-linux-check.sh
# makes. It needs bash and curl, and root only to prepare: two small disks in
# memory, and another user for everything else. A service that already runs is
# left alone. The script removes everything that it created.
set -uo pipefail
if [ "$(id -u)" != 0 ]; then echo "Please run it as root: sudo $0"; exit 1; fi
command -v curl >/dev/null || { echo "curl is missing: apt install curl"; exit 1; }
# What is mounted from here on is invisible to others and disappears at the end.
[ -n "${AYUGRAM_CHECK:-}" ] || AYUGRAM_CHECK=1 exec unshare --mount bash "$0" "$@"
cd "$(dirname "$0")" || exit 1
image=${1:-}
id=ayugram-check-$$
user=65532
port=18443
work=$(mktemp -d /var/tmp/ayugram-check.XXXXXX) || exit 1
containers=() service= failed=0

finish() {
	[ $? = 0 ] || [ "$failed" != 0 ] || failed=1
	trap - EXIT
	[ -z "$service" ] || kill -9 "$service" 2>/dev/null
	for c in "${containers[@]}"; do docker rm -f "$c" >/dev/null 2>&1; done
	[ -z "$image" ] || docker volume rm "$id" >/dev/null 2>&1
	cd /
	umount "$work/small" "$work/full" "$work/check" && rm -rf "$work"
	if [ "$failed" = 0 ]; then echo "ALL CHECKS PASSED"; else echo "$failed CHECKS FAILED"; fi
	exit "$((failed > 0))"
}
trap finish EXIT
trap 'failed=$((failed + 1)); exit' INT TERM

# check <what> <command...>
check() {
	local what=$1 out begin=$SECONDS
	shift
	if out=$("$@" 2>&1); then
		echo "ok    $what ($((SECONDS - begin)) s)"
	else
		echo "FAIL  $what ($((SECONDS - begin)) s)"
		printf '%s\n' "$out" | sed 's/^/      /'
		failed=$((failed + 1))
	fi
}

# eventually <command...>: succeeds within 30 seconds
eventually() {
	for _ in $(seq 60); do
		"$@" >/dev/null 2>&1 && return
		sleep 0.5
	done
	"$@"
}

# says <text> <command...>: the output contains the text
says() {
	local text=$1 out
	shift
	out=$("$@" 2>&1)
	printf '%s\n' "$out"
	grep -qF -- "$text" <<<"$out"
}

same() { [ -n "$1" ] && [ "$1" = "$2" ] || { echo "'$1' and '$2'"; return 1; }; }

answers() { # <address>
	local code
	code=$(curl -sk -m 5 -o /dev/null -w '%{http_code}' "https://$1/v1/server")
	[ "$code" = 401 ] || { echo "answer: $code"; return 1; }
}

private() { # <folder>: nobody else can read anything
	local bad
	bad=$(find "$1" \( -type d ! -perm 700 -o -type f ! -perm 600 -o ! -user $user \) -exec ls -ldn {} +
		[ -f "$1/ayugram.db" ] || echo "no database")
	[ -z "$bad" ] || { echo "$bad"; return 1; }
}

no_panic() { ! "$@" 2>&1 | grep -E 'panic:|goroutine [0-9]+ \['; }

# pin <command...>: the fingerprint in a new link
pin() { "$@" link -address 192.0.2.1 2>/dev/null | sed -n 's|^ayusrv1://[^/]*/\([^/]*\)/.*|\1|p'; }

mkdir "$work/check" "$work/tmp" "$work/small" "$work/full" "$work/root"
chmod 755 "$work"
chown $user:$user "$work/tmp"
# Another user cannot enter the home folder of root.
mount --bind . "$work/check" && mount -o remount,bind,ro "$work/check" || exit 1
mount -t tmpfs -o size=48m,mode=700,uid=$user,gid=$user tmpfs "$work/small" || exit 1
mount -t tmpfs -o size=64k,mode=700,uid=$user,gid=$user tmpfs "$work/full" || exit 1
cd "$work/check" || exit 1

user_command=(setpriv --reuid=$user --regid=$user --clear-groups --no-new-privs
	env -i PATH="$PATH" HOME="$work/tmp" TMPDIR="$work/tmp")
as_user() { "${user_command[@]}" "$@"; }

echo "Linux $(uname -r) on $(uname -m), $(nproc) processors, $(awk '/^MemTotal/ {print int($2 / 1024)}' /proc/meminfo) MB of memory"

# --- the tests ------------------------------------------------------------------
# As a normal user, because root may read and write everything. The disk
# $work/small gets full in one test.
tests() { # <folder> <options...>
	local folder=$1 log
	log=$(mktemp "$work/${1//\//-}.XXXXXX.log") || return 1
	shift
	(cd "tests/$folder" && as_user AYUGRAM_TEST_SMALL_DISK="$work/small" ./run.test -test.v -test.timeout 3h "$@") >"$log" 2>&1 || {
		cat "$log" # all of it, because the reason can be anywhere
		echo "In short:"
		grep -E '^ *--- FAIL|^panic' "$log"
		return 1
	}
}
for t in wire store faketg httpapi app cmd/devserver; do
	check "tests of $t" tests "$t"
done
check "tests of recorder" tests recorder -test.skip '^TestDay$'
check "the test with the full disk has run" grep -- '^--- PASS: TestFullDisk ' "$work"/recorder*.log

# --- the program ----------------------------------------------------------------
data=$work/tmp/data
log=$work/service.log
program() { as_user AYUGRAM_DATA="$data" "$work/check/ayugram-server" "$@"; }
# exec, so that $service is the program and not a shell around it
start() {
	exec "${user_command[@]}" AYUGRAM_DATA="$data" "$work/check/ayugram-server" run -listen 127.0.0.1:$port >>"$log" 2>&1 &
	service=$!
	disown
}
ended() { # <how>: ends the service and prints its exit code
	kill "$1" "$service"
	timeout 30 tail --pid="$service" -f /dev/null || return 1
}

cp ayugram-server "$work/root/program"
check "needs no library: runs in an empty folder" chroot "$work/root" /program version
start
check "starts and waits for an account" eventually grep -F "Open a terminal and run: ayugram-server login" "$log"
check "HTTPS answers" eventually answers 127.0.0.1:$port
check "status" says "Service: running" program status
check "login without a terminal explains itself" says "a login needs a terminal" program login
check "a second service is refused" says "in use by another ayugram-server" program run
before=$(pin program)
check "only the owner can read the data" private "$data"
check "stops when it is told to" ended -TERM
check "ended cleanly" grep -F "ayugram-server has stopped" "$log"
start
check "restart: answers again" eventually answers 127.0.0.1:$port
check "restart: same certificate" same "$before" "$(pin program)"
check "kill" ended -KILL
start
check "kill: answers again" eventually answers 127.0.0.1:$port
check "kill: same certificate" same "$before" "$(pin program)"
check "kill: devices are kept" says "3  AyuGram" program devices
ended -TERM
service=
check "no panic" no_panic cat "$log"
full() { ! as_user AYUGRAM_DATA="$work/full" timeout 30 "$work/check/ayugram-server" run -listen 127.0.0.1:$port >"$work/full.log" 2>&1; }
check "full disk at the first start: ends" full
check "full disk at the first start: says why" grep -F full "$work/full.log"
check "full disk at the first start: no panic" no_panic cat "$work/full.log"

# Two artificial days with up to 2,000 channels. It only calculates, and takes
# by far the longest on a slow processor.
check "tests of recorder, simulated days" tests recorder -test.run '^TestDay$'
echo "      $(cat "$work"/*.log | grep -c '^--- PASS') tests passed, skipped: $(cat "$work"/*.log | sed -n 's/^--- SKIP: \([^ ]*\).*/\1/p' | tr '\n' ' ')"

# --- the Docker image -----------------------------------------------------------
[ -n "$image" ] || exit 0
docker image inspect -f '      {{.Architecture}}, {{.Size}} bytes' "$image" || { failed=$((failed + 1)); exit; }

logs() { docker logs "$1" 2>&1 | grep -F -- "$2"; } # <container> <text>
inside() { docker exec "$id-service" ayugram-server "$@"; }
answers_outside() { answers "$(docker port "$id-service" 8443/tcp | head -1)"; }
ended_with() { # <container> <exit code>
	local code
	code=$(timeout 60 docker wait "$1") || return 1
	docker logs "$1" 2>&1
	[ "$code" = "$2" ] || { echo "exit code $code"; return 1; }
}
containers=("$id-service" "$id-terminal" "$id-full")

docker run -d --name "$id-service" -v "$id:/data" -p 127.0.0.1::8443 "$image" >/dev/null
check "image: waits and says what to do" eventually logs "$id-service" "Open a terminal and run: ayugram-server login"
check "image: HTTPS answers" eventually answers_outside
check "image: status" says "Service: running" inside status
check "image: login without a terminal explains itself" says "a login needs a terminal" inside login
check "image: a second service is refused" says "in use by another ayugram-server" inside run
before=$(pin inside)
check "image: only the owner can read the data" private "$(docker volume inspect -f '{{.Mountpoint}}' "$id")"
docker restart "$id-service" >/dev/null
check "image: restart: answers again" eventually answers_outside
check "image: restart: ended cleanly" logs "$id-service" "ayugram-server has stopped"
check "image: restart: same certificate" same "$before" "$(pin inside)"
docker kill "$id-service" >/dev/null
docker start "$id-service" >/dev/null
check "image: kill: answers again" eventually answers_outside
check "image: kill: same certificate" same "$before" "$(pin inside)"
check "image: kill: devices are kept" says "3  AyuGram" inside devices
check "image: no panic" no_panic docker logs "$id-service"

docker run -dit --name "$id-terminal" "$image" >/dev/null
check "image: with a terminal: explains the login" eventually logs "$id-terminal" "Press Ctrl+C at any time to stop"
docker kill -s INT "$id-terminal" >/dev/null
check "image: with a terminal: stops at Ctrl+C" ended_with "$id-terminal" 1

docker run -d --name "$id-full" --tmpfs "/data:size=64k,uid=$user,gid=$user,mode=700" "$image" >/dev/null
check "image: full disk at the first start: a clear error" ended_with "$id-full" 1
check "image: full disk at the first start: says why" logs "$id-full" full
check "image: full disk at the first start: no panic" no_panic docker logs "$id-full"
