#!/usr/bin/env bash

set -euo pipefail

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd -- "$SCRIPT_DIR/../.." && pwd)
REPORT_DIR=${HTTP11PROBE_REPORT_DIR:-${TMPDIR:-/tmp}/uhttp-http11probe-report}
HTTP11PROBE_REPO=${HTTP11PROBE_REPO:-https://github.com/http-arena/Http11Probe.git}
HTTP11PROBE_COMMIT=${HTTP11PROBE_COMMIT:-d91311da62c48bf8985818545abc29069a882eb4}
HTTP11PROBE_PORT=${HTTP11PROBE_PORT:-19702}
HTTP11PROBE_TIMEOUT=${HTTP11PROBE_TIMEOUT:-3}
HTTP11PROBE_BACKEND=${HTTP11PROBE_BACKEND:-native} # native | stdio | both
HTTP11PROBE_DLL=${HTTP11PROBE_DLL:-}
HTTP11PROBE_IMAGE=${HTTP11PROBE_IMAGE:-uhttp-http11probe:${HTTP11PROBE_COMMIT:0:12}}
HTTP11PROBE_USE_DOCKER=${HTTP11PROBE_USE_DOCKER:-auto} # auto | 1 | 0

if [[ "$REPORT_DIR" != /* ]]; then
	echo "HTTP11PROBE_REPORT_DIR must be an absolute path" >&2
	exit 1
fi
case "$HTTP11PROBE_BACKEND" in
native | stdio | both) ;;
*)
	echo "HTTP11PROBE_BACKEND must be native, stdio, or both (got: $HTTP11PROBE_BACKEND)" >&2
	exit 1
	;;
esac
for command in go git; do
	if ! command -v "$command" >/dev/null 2>&1; then
		echo "Required command not found: $command" >&2
		exit 1
	fi
done

RUNNER_MODE=""
if [[ -n "$HTTP11PROBE_DLL" ]]; then
	if ! command -v dotnet >/dev/null 2>&1; then
		echo "HTTP11PROBE_DLL requires dotnet in PATH" >&2
		exit 1
	fi
	RUNNER_MODE="dll"
elif [[ "$HTTP11PROBE_USE_DOCKER" == "1" ]]; then
	if ! command -v docker >/dev/null 2>&1; then
		echo "HTTP11PROBE_USE_DOCKER=1 but docker was not found" >&2
		exit 1
	fi
	RUNNER_MODE="docker"
elif [[ "$HTTP11PROBE_USE_DOCKER" == "0" ]]; then
	if ! command -v dotnet >/dev/null 2>&1; then
		echo "HTTP11PROBE_USE_DOCKER=0 but dotnet was not found" >&2
		exit 1
	fi
	RUNNER_MODE="dotnet"
else
	if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
		RUNNER_MODE="docker"
	elif command -v dotnet >/dev/null 2>&1; then
		RUNNER_MODE="dotnet"
	else
		echo "Need either Docker or the .NET SDK (8/9/10) to run Http11Probe" >&2
		exit 1
	fi
fi

START_TIME=$(date +%s)
BUILD_DIR=""
REPORT_STAGE=""
REPORT_BACKUP=""
SERVER_PID=""

cleanup() {
	if [[ -n "$SERVER_PID" ]] && kill -0 "$SERVER_PID" 2>/dev/null; then
		kill "$SERVER_PID" 2>/dev/null || true
		wait "$SERVER_PID" 2>/dev/null || true
	fi
	if [[ -n "$BUILD_DIR" ]]; then
		rm -rf -- "$BUILD_DIR"
	fi
	if [[ -n "$REPORT_STAGE" ]]; then
		rm -rf -- "$REPORT_STAGE"
	fi
	if [[ -n "$REPORT_BACKUP" ]]; then
		if [[ -e "$REPORT_BACKUP/report" && ! -e "$REPORT_DIR" ]]; then
			mv -- "$REPORT_BACKUP/report" "$REPORT_DIR"
		fi
		rm -rf -- "$REPORT_BACKUP"
	fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

BUILD_DIR=$(mktemp -d "${TMPDIR:-/tmp}/uhttp-http11probe-build.XXXXXX")
REPORT_STAGE=$(mktemp -d "${TMPDIR:-/tmp}/uhttp-http11probe-report-stage.XXXXXX")

prepare_probe() {
	case "$RUNNER_MODE" in
	dll)
		if [[ ! -f "$HTTP11PROBE_DLL" ]]; then
			echo "HTTP11PROBE_DLL does not exist: $HTTP11PROBE_DLL" >&2
			exit 1
		fi
		;;
	docker)
		if ! docker image inspect "$HTTP11PROBE_IMAGE" >/dev/null 2>&1; then
			echo "Building Http11Probe Docker image $HTTP11PROBE_IMAGE ($HTTP11PROBE_COMMIT)..."
			docker build \
				--build-arg "HTTP11PROBE_REPO=$HTTP11PROBE_REPO" \
				--build-arg "HTTP11PROBE_COMMIT=$HTTP11PROBE_COMMIT" \
				-t "$HTTP11PROBE_IMAGE" \
				"$SCRIPT_DIR"
		fi
		;;
	dotnet)
		local sdk_major
		sdk_major=$(dotnet --version | cut -d. -f1)
		if [[ -z "$sdk_major" || "$sdk_major" -lt 8 ]]; then
			echo "Need .NET SDK 8.0+ (found: $(dotnet --version))" >&2
			exit 1
		fi
		echo "Fetching and building Http11Probe ($HTTP11PROBE_COMMIT) with .NET SDK $(dotnet --version)..."
		mkdir -p "$BUILD_DIR/probe-src"
		git -C "$BUILD_DIR/probe-src" init -q .
		git -C "$BUILD_DIR/probe-src" remote add origin "$HTTP11PROBE_REPO"
		git -C "$BUILD_DIR/probe-src" fetch -q --depth 1 origin "$HTTP11PROBE_COMMIT"
		git -C "$BUILD_DIR/probe-src" checkout -q FETCH_HEAD
		if [[ "$sdk_major" -lt 10 ]]; then
			local tfm="net${sdk_major}.0"
			sed -E -i.bak \
				-e "s/net10\.0/${tfm}/g" \
				-e "s/<TargetFrameworks>[^<]+<\/TargetFrameworks>/<TargetFrameworks>${tfm}<\/TargetFrameworks>/g" \
				"$BUILD_DIR/probe-src/src/Http11Probe/Http11Probe.csproj" \
				"$BUILD_DIR/probe-src/src/Http11Probe.Cli/Http11Probe.Cli.csproj"
		fi
		dotnet publish "$BUILD_DIR/probe-src/src/Http11Probe.Cli/Http11Probe.Cli.csproj" \
			-c Release -o "$BUILD_DIR/probe-out" --nologo -v quiet
		HTTP11PROBE_DLL="$BUILD_DIR/probe-out/Http11Probe.Cli.dll"
		;;
	esac
}

run_one_backend() {
	local backend="$1"
	local out_dir="$REPORT_STAGE/$backend"
	mkdir -p "$out_dir"

	cd "$REPO_ROOT"
	if [[ "$backend" == "stdio" ]]; then
		go build -tags=stdio -o "$BUILD_DIR/uhttp-probe-$backend" ./uhttp/http11probe/server
	else
		go build -o "$BUILD_DIR/uhttp-probe-$backend" ./uhttp/http11probe/server
	fi

	local listen_host="127.0.0.1"
	local target_host="127.0.0.1"
	if [[ "$RUNNER_MODE" == "docker" && $(uname -s) != Linux ]]; then
		listen_host="0.0.0.0"
		target_host="host.docker.internal"
	fi

	if (exec 3<>"/dev/tcp/127.0.0.1/$HTTP11PROBE_PORT") 2>/dev/null; then
		echo "Port $HTTP11PROBE_PORT is already in use" >&2
		exit 1
	fi

	"$BUILD_DIR/uhttp-probe-$backend" -addr "${listen_host}:${HTTP11PROBE_PORT}" >"$out_dir/server.log" 2>&1 &
	SERVER_PID=$!

	local ready=false
	for ((attempt = 0; attempt < 100; attempt++)); do
		if ! kill -0 "$SERVER_PID" 2>/dev/null; then
			cat "$out_dir/server.log" >&2
			exit 1
		fi
		if (exec 3<>"/dev/tcp/127.0.0.1/$HTTP11PROBE_PORT") 2>/dev/null; then
			ready=true
			break
		fi
		sleep 0.1
	done
	if [[ "$ready" != true ]]; then
		echo "uhttp probe server ($backend) did not listen on ${listen_host}:${HTTP11PROBE_PORT}" >&2
		exit 1
	fi

	local probe_rc=0
	if [[ "$RUNNER_MODE" == "docker" ]]; then
		local -a net_args=(--network host)
		if [[ $(uname -s) != Linux ]]; then
			net_args=(--add-host=host.docker.internal:host-gateway)
		fi
		docker run --rm "${net_args[@]}" \
			--mount "type=bind,src=$out_dir,dst=/reports" \
			"$HTTP11PROBE_IMAGE" \
			--host "$target_host" --port "$HTTP11PROBE_PORT" \
			--timeout "$HTTP11PROBE_TIMEOUT" \
			--output /reports/results.json \
			>"$out_dir/console.txt" 2>&1 || probe_rc=$?
	else
		dotnet "$HTTP11PROBE_DLL" \
			--host "$target_host" --port "$HTTP11PROBE_PORT" \
			--timeout "$HTTP11PROBE_TIMEOUT" \
			--output "$out_dir/results.json" \
			>"$out_dir/console.txt" 2>&1 || probe_rc=$?
	fi

	kill "$SERVER_PID" 2>/dev/null || true
	wait "$SERVER_PID" 2>/dev/null || true
	SERVER_PID=""

	if [[ ! -s "$out_dir/results.json" ]]; then
		cat "$out_dir/console.txt" >&2
		echo "Http11Probe ($backend) did not produce results.json" >&2
		exit 1
	fi

	local summary
	summary=$(grep "Score:" "$out_dir/console.txt" | tail -n 1 || true)
	echo "[$backend] $summary"

	# Fail the run if any scored test failed or errored.
	local bad_lines
	bad_lines=$(grep -E "  (FAIL|ERR) " "$out_dir/console.txt" || true)
	if [[ -n "$bad_lines" ]]; then
		echo "[$backend] failures/errors:" >&2
		echo "$bad_lines" >&2
		return 1
	fi
	if [[ "$probe_rc" -ne 0 ]]; then
		echo "[$backend] Http11Probe exited with code $probe_rc" >&2
		return "$probe_rc"
	fi
	return 0
}

prepare_probe

declare -a BACKENDS=()
case "$HTTP11PROBE_BACKEND" in
both) BACKENDS=(native stdio) ;;
*) BACKENDS=("$HTTP11PROBE_BACKEND") ;;
esac

OVERALL_RC=0
for backend in "${BACKENDS[@]}"; do
	if ! run_one_backend "$backend"; then
		OVERALL_RC=1
	fi
done

cd "$REPO_ROOT"
COMMIT=$(git rev-parse HEAD 2>/dev/null || echo "unknown")
SOURCE_STATE=clean
if [[ "$COMMIT" == "unknown" ]]; then
	SOURCE_STATE="non-git working tree"
elif ! git diff --quiet HEAD -- 2>/dev/null; then
	SOURCE_STATE="tracked changes present"
fi
GO_VERSION=$(go version)
KERNEL=$(uname -srm)
RUN_DATE=$(date -u '+%Y-%m-%dT%H:%M:%SZ')
DURATION_SECONDS=$(($(date +%s) - START_TIME))

{
	echo "# Http11Probe report metadata"
	echo
	echo "- UIO commit: \`$COMMIT\`"
	echo "- Source state: \`$SOURCE_STATE\`"
	echo "- Generated: \`$RUN_DATE\`"
	echo "- Duration: \`$DURATION_SECONDS seconds\`"
	echo "- Go: \`$GO_VERSION\`"
	echo "- Kernel: \`$KERNEL\`"
	echo "- Runner mode: \`$RUNNER_MODE\`"
	echo "- Http11Probe repo: \`$HTTP11PROBE_REPO\`"
	echo "- Http11Probe commit: \`$HTTP11PROBE_COMMIT\`"
	echo "- Backends: \`${BACKENDS[*]}\`"
	echo
	echo "## Summary"
	echo
	for backend in "${BACKENDS[@]}"; do
		summary=$(grep "Score:" "$REPORT_STAGE/$backend/console.txt" | tail -n 1 | sed 's/^[[:space:]]*//')
		echo "- \`$backend\`: $summary"
	done
} >"$REPORT_STAGE/METADATA.md"

mkdir -p "$(dirname -- "$REPORT_DIR")"
REPORT_BACKUP=$(mktemp -d "${TMPDIR:-/tmp}/uhttp-http11probe-report-backup.XXXXXX")
if [[ -e "$REPORT_DIR" ]]; then
	mv -- "$REPORT_DIR" "$REPORT_BACKUP/report"
fi
if ! mv -- "$REPORT_STAGE" "$REPORT_DIR"; then
	if [[ -e "$REPORT_BACKUP/report" ]]; then
		mv -- "$REPORT_BACKUP/report" "$REPORT_DIR"
	fi
	exit 1
fi
REPORT_STAGE=""
rm -rf -- "$REPORT_BACKUP"
REPORT_BACKUP=""

echo "Http11Probe report: $REPORT_DIR/METADATA.md"
exit "$OVERALL_RC"
