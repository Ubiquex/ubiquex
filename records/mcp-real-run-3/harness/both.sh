#!/bin/bash
# both.sh <json>: to both runs, then what each did, short
U=${WORK:?the work directory}
for r in ${RUNS:-one two}; do wc -l < $U/runs/$r/events.jsonl > $U/$r.was; $U/say.sh $r "$1" > $U/$r.out & done; wait
for r in ${RUNS:-one two}; do echo "######## $r"; python3 - $U/runs/$r/events.jsonl $(cat $U/$r.was) <<'PY'
import json,sys
for i,l in enumerate(open(sys.argv[1])):
    if i<int(sys.argv[2]): continue
    r=json.loads(l); m=r.get('message'); k=r['event']
    if k=='client' and isinstance(m,dict) and m.get('method')=='tools/call': print('>',m['params']['name'],json.dumps(m['params'].get('arguments'),ensure_ascii=False)[:1500])
    elif k=='server' and isinstance(m,dict) and 'content' in m.get('result',{}):
        t=''.join(c.get('text','') for c in m['result']['content']); print('  <',len(t),'ERROR '+t[:900] if m['result'].get('isError') else t[:0 if m['result'].get('isError') else 160])
    elif k=='agent': print('AGENT:',r['text'])
    elif k=='page': print('PAGE',r['number'],r['mode'],r.get('error',''),r.get('status'),r.get('after','')[:150].replace('\n',' '))
    elif k in('by_hand','restart'): print(k,r.get('change'),r.get('note'),r.get('answer'))
PY
done
