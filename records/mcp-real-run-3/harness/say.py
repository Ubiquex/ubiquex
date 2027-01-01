#!/usr/bin/env python3
"""say.py <work dir> <run> <json>    Hand run.py what the person says or does, and print the agent's last words."""
import json, os, sys, time
run = f"{sys.argv[1]}/runs/{sys.argv[2]}"
json.loads(sys.argv[3])
if os.path.exists(run + "/answer"):
    os.remove(run + "/answer")
open(run + "/say", "w").write(sys.argv[3])
for _ in range(1100):
    if os.path.exists(run + "/answer"):
        time.sleep(0.2)
        print(open(run + "/answer").read())
        break
    time.sleep(0.5)
else:
    print("still at it")
