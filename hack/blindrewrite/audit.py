"""Audit blind-rewrite agents: flag any tool call that reads the original repo, another sandbox,
_rewrites, git history, a module-cache copy of this repo or the internet, and any file written outside
the agent's own sandbox. Usage: python3 -I hack/blindrewrite/audit.py <dir of agent-*.jsonl transcripts>
Writes of code (heredocs, Write/Edit content) are not scanned: only what an agent read or ran."""
import json, re, sys, glob, os
ORIG = os.environ.get("ORIG_REPO", os.path.abspath(os.path.join(os.path.dirname(__file__), "../..")))
rows = []
for path in sorted(glob.glob(sys.argv[1] + "/agent-*.jsonl")):
    calls, first, blind, exposed = [], None, False, []
    for line in open(path, errors="replace"):
        if "BLIND REWRITE" in line: blind = True
        try: ev = json.loads(line)
        except Exception: continue
        msg = ev.get("message") or {}
        content = msg.get("content")
        if first is None and ev.get("type") == "user" and content:
            t = content if isinstance(content, str) else " ".join(c.get("text", "") for c in content if isinstance(c, dict) and c.get("type") == "text")
            if t.strip(): first = t
        if isinstance(content, list):
            for c in content:
                if isinstance(c, dict) and c.get("type") == "tool_use":
                    calls.append((c.get("name"), json.dumps(c.get("input"))))
                if isinstance(c, dict) and c.get("type") == "tool_result":
                    r = c.get("content"); r = r if isinstance(r, str) else json.dumps(r)
                    for l in r.split("\n"):
                        if "_rewrites/" in l or ORIG + "/" in l: exposed.append(l.strip()[:160])
    if not blind or not first: continue
    m = re.search(r"(/tmp/claude-0/s/\d+/scratchpad/(?:full|blind)/[\w.-]+)", first)
    if not m: print("?? no workdir:", os.path.basename(path), first[:120].replace("\n"," ")); continue
    wd = m.group(1); sandroot = os.path.dirname(wd)
    bad = []
    outside = []
    for name, inp in calls:
        if name in ("SubagentHandback", "TaskStop"): continue
        d = json.loads(inp) if inp != "null" else {}
        if name in ("Write", "Edit", "NotebookEdit"):
            fp = d.get("file_path", "")
            if not fp.startswith(wd + "/"): outside.append((name, fp))
            continue
        if name == "Bash":
            s = re.sub(r"<<-?\s*'?(\w+)'?\n.*?\n\1\b", "<<HEREDOC", d.get("command", ""), flags=re.S)
        else:
            s = json.dumps(d)
        reasons = []
        if ORIG in s: reasons.append("original repo")
        for other in re.findall(re.escape(sandroot) + r"/([\w-]+(?:\.[\w-]+)*)", s):
            if sandroot + "/" + other != wd: reasons.append("outside sandbox: " + other)
        if re.search(r"\b_rewrites\b", s): reasons.append("_rewrites")
        if re.search(r"\bgit\s+(-C\s+\S+\s+)?(log|show|blame|reflog|clone)\b|/\.git\b", s): reasons.append("git history?")
        if re.search(r"pkg/mod/github\.com/argoproj-labs", s): reasons.append("module cache copy")
        if name in ("WebFetch", "WebSearch") or "github.com/argoproj-labs/gitops-promoter/" in s: reasons.append("internet")
        if re.search(r"(^|[\s;&|(])(cd|ls|cat|find|grep|rg|head|tail|sed|less)\s+(/|~)(?!tmp/claude-0/s/)", s) and wd not in s: reasons.append("absolute path outside sandbox?")
        if reasons: bad.append((name, sorted(set(reasons)), s[:220]))
    rows.append((os.path.basename(wd), len(calls), bad, outside, exposed))
    continue
    rows.append((os.path.basename(wd), len(calls), bad))
tot=0
for wd, n, bad, outside, exposed in sorted(rows):
    tot+=n
    print(f"{wd:42s} calls={n:3d} flagged-reads={len(bad)} writes-outside-sandbox={len(outside)} protected-lines-in-output={len(exposed)}")
    for e in exposed[:4]: print("     SAW", e)
    for b in bad[:6]: print("     READ", b)
    for o in outside[:4]: print("     WRITE", o)
print("total tool calls inspected:", tot)
print("agents audited:", len(rows))
