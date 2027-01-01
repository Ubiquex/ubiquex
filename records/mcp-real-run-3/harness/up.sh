#!/bin/bash
# up.sh [name]: the closed network, in the background
U=${WORK:?the work directory}; n=${1:-net}
rm -f $U/$n.sock $U/$n.sock.pid
AZURE_MEMBER=azure_resources nohup $U/bin/closed $U/mirror $U/$n.sock > $U/$n.log 2>&1 &
for i in $(seq 40); do [ -e $U/$n.sock.pid ] && break; sleep 0.5; done; cat $U/$n.log
