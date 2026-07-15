#!/usr/bin/env bash

set -e

WAIT_TIME=$1

function int_handler() {
	sleep "$WAIT_TIME"
	exit "$WAIT_TIME"
}

trap int_handler INT
echo ready

while true; do sleep 0.1; done
