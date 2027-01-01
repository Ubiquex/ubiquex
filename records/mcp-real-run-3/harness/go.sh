#!/bin/bash
# go.sh <run> [model]: a closed network and an agent of its own
U=${WORK:?the work directory}; $U/up.sh $1; mkdir -p $U/runs/$1
nohup python3 $U/harness/run.py $U $@ > $U/runs/$1/run.log 2>&1 &
sleep 1.5
