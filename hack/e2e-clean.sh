#!/usr/bin/env bash
# PIDs and container IDs are split into arguments on purpose.
# shellcheck disable=SC2086
# Removes what end-to-end runs left behind: Talos clusters, QEMU processes,
# helper containers and work directories. DRY_RUN=1 lists without removing.
# Only work directories named tmc-e2e-* in the temporary directories are
# touched; a directory given as E2E_WORKDIR is the caller's to remove.
set -uo pipefail

dry_run=${DRY_RUN:-}
label=talos-machineconfig-controller.e2e

run() {
	echo "+ $*"
	[[ -n $dry_run ]] || "$@"
}

# A live run's cluster and directory look exactly like leftovers.
if [[ -z ${FORCE:-} ]] && pgrep -f 'e2e\.test' >/dev/null; then
	echo "An e2e run is still running (pgrep -fl e2e.test); stop it first, or set FORCE=1." >&2
	exit 1
fi

if [[ -z $dry_run && $(id -u) -ne 0 ]] && pgrep -f 'qemu-system.*/tmc-e2e-' >/dev/null; then
	echo "QEMU processes of an e2e run are running as root; run this with sudo." >&2
	exit 1
fi

# sudo resets TMPDIR, so a QEMU run's directory sits in /tmp and a Docker
# run's in the invoking user's TMPDIR.
tmpdirs=(/private/tmp /tmp)
[[ -n ${TMPDIR:-} ]] && tmpdirs+=("$TMPDIR")
if [[ -n ${SUDO_USER:-} ]]; then
	user_tmp=$(sudo -u "$SUDO_USER" getconf DARWIN_USER_TEMP_DIR 2>/dev/null || true)
	[[ -n $user_tmp ]] && tmpdirs+=("$user_tmp")
fi
workdirs=()
for t in "${tmpdirs[@]}"; do
	for d in "${t%/}"/tmc-e2e-*/; do
		[[ -d $d ]] || continue
		d=$(cd "$d" && pwd -P)
		[[ " ${workdirs[*]-} " == *" $d "* ]] || workdirs+=("$d")
	done
done

# talosctl reads the provisioner from the cluster's state.
for d in "${workdirs[@]-}"; do
	[[ -n $d ]] || continue
	for s in "$d"/state/*/; do
		[[ -f $s/state.yaml ]] || continue
		run talosctl cluster destroy --name "$(basename "$s")" --state "$d/state" --force
	done
done

# A run killed before its cleanup, or a work directory removed by hand,
# leaves VMs and the vmnet helper that talosctl can no longer find. They keep
# the subnet's addresses and answer for the next cluster on it.
pids=$(pgrep -f 'qemu-system.*/tmc-e2e-' || true)
if [[ -n $pids ]]; then
	run kill $pids
	if [[ -z $dry_run ]]; then
		sleep 3
		pids=$(pgrep -f 'qemu-system.*/tmc-e2e-' || true)
		[[ -z $pids ]] || run kill -9 $pids
	fi
fi

# Docker-provisioned Talos nodes whose state is gone.
for name in $(docker ps -a --filter label=talos.cluster.name --format '{{.Label "talos.cluster.name"}}' 2>/dev/null | sort -u); do
	[[ $name == tmc-* ]] || continue
	run talosctl cluster destroy --provisioner docker --name "$name" --force
done

# Helper containers carry the label; runs before it was added match by name.
# The pull-through caches keep their volumes, so the next run starts warm.
containers=$(
	{
		docker ps -aq --filter "label=$label" 2>/dev/null
		docker ps -a --format '{{.ID}} {{.Names}}' 2>/dev/null |
			awk '$2 ~ /^tmc-.*-(registry|artifacts|cache-.+)$/ {print $1}'
	} | sort -u
)
[[ -z $containers ]] || run docker rm -f $containers

# The directories hold the clusters' secrets and kubeconfigs.
for d in "${workdirs[@]-}"; do
	[[ -n $d ]] && run rm -rf "$d"
done

echo "e2e leftovers removed${dry_run:+ (dry run: nothing was changed)}."
