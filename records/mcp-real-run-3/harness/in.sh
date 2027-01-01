#!/bin/bash
# in.sh <name> command...: run it inside
U=${WORK:?the work directory}; P=$(cat $U/$1.sock.pid); shift
exec nsenter -t $P -U -n -m --preserve-credentials "$@"
