#!/bin/sh
# Drops TCP to the Kubernetes API port on this node, except over loopback,
# while $CONTROL_URL answers. kube-apiserver and etcd keep running, so the
# outage ends with etcd as it was. Removing the table ends the outage at once.
set -u

table=tmc_e2e_apiblock
blocked=false
misses=0

unblock() {
	nft delete table inet "$table" 2>/dev/null
	blocked=false
}

block() {
	nft -f - <<-EOF
	table inet $table {
		chain input {
			type filter hook input priority -10; policy accept;
			iifname != "lo" tcp dport 6443 drop
		}
	}
	EOF
}

trap 'unblock; exit 0' TERM INT
unblock
while :; do
	if wget -q -T 2 -O /dev/null "$CONTROL_URL" 2>/dev/null; then
		misses=0
		if [ "$blocked" = false ] && block; then
			blocked=true
			echo "$(date -u +%FT%TZ) blocking the Kubernetes API"
		fi
	elif [ "$blocked" = true ]; then
		# One lost request to the host does not end the outage.
		misses=$((misses + 1))
		if [ "$misses" -ge 3 ]; then
			unblock
			echo "$(date -u +%FT%TZ) unblocked the Kubernetes API"
		fi
	fi
	sleep 1
done
