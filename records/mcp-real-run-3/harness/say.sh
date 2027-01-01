#!/bin/bash
# say.sh <run> <json>: in the background, answer in runs/<run>/answer; waits up to 95 s
U=${WORK:?the work directory}; timeout 95 python3 $U/harness/say.py $U "$1" "$2"
