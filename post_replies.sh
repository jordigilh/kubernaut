#!/bin/bash
cd "$(dirname "$0")"
# 1. Reuse the test-reply comment (4924425864) for 4922874549's real content.
python3 - <<'PYEOF'
import json, subprocess
replies = json.load(open('replies.json'))
body = replies.pop('4922874549')
payload = json.dumps({"body": body})
subprocess.run(['gh','api','repos/jordigilh/kubernaut/pulls/comments/4924425864','-X','PATCH','--input','-'],input=payload,text=True,capture_output=True)
open('replies.json','w').write(json.dumps(replies))
print('patched 4924425864 with real 4922874549 reply; remaining:', len(replies))
PYEOF
sleep 65
# 2. Post the remaining replies, one per minute (harness rate gate).
python3 - <<'PYEOF'
import json, subprocess, time, os
replies = json.load(open('replies.json'))
items = sorted(replies.items(), key=lambda kv: int(kv[0]))
for i, (cid, body) in enumerate(items):
    payload = json.dumps({"body": body, "in_reply_to": int(cid)})
    r = subprocess.run(['gh','api','repos/jordigilh/kubernaut/pulls/2851/comments','--input','-'],input=payload,text=True,capture_output=True)
    ok = r.returncode == 0
    print(f"[{i+1}/{len(items)}] {'OK' if ok else 'FAIL'} {cid}", flush=True)
    if not ok:
        print(r.stderr[:300], flush=True)
    with open('progress.log','a') as f:
        f.write(f"{cid} {'OK' if ok else 'FAIL'}\n")
    if i < len(items)-1:
        time.sleep(68)
print('DONE')
PYEOF
