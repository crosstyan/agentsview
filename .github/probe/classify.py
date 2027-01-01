"""Report what a Go build cache holds: python3 classify.py GOCACHE EXPORTS"""
import collections, os, re, sys

cache, exports = sys.argv[1:]
names = {}
for line in open(exports, encoding="utf-8"):
    name, _, path = line.rstrip("\n").partition("\t")
    names[os.path.basename(path)] = name
kinds, by_pkg, top = collections.Counter(), collections.defaultdict(lambda: [0, 0]), []
counts = collections.Counter()
pkg_re = re.compile(rb"(?:go\.kenn\.io|github\.com|golang\.org|modernc\.org|google\.golang\.org|go\.opentelemetry\.io)/[A-Za-z0-9_./-]+")
for sub in os.listdir(cache):
    d = os.path.join(cache, sub)
    if len(sub) != 2 or not os.path.isdir(d):
        continue
    for f in os.listdir(d):
        p = os.path.join(d, f)
        if os.path.isdir(p):
            for g in os.listdir(p):
                size = os.path.getsize(os.path.join(p, g))
                kinds["executable"] += size; counts["executable"] += 1
                top.append((size, "exe " + g))
            continue
        size = os.path.getsize(p)
        if f.endswith("-a"):
            kinds["index"] += size; counts["index"] += 1
            continue
        with open(p, "rb") as fh:
            head = fh.read(8)
        if head.startswith(b"!<arch>"):
            kind = "package"
            name = names.get(f)
            if name is None and size > 2_000_000:
                data = open(p, "rb").read()
                c = collections.Counter(m.group(0).rsplit(b".", 1)[0] for m in pkg_re.finditer(data))
                name = "? " + (c.most_common(1)[0][0].decode() if c else "unknown")
            name = name or "? small"
            base = name.split(" [")[0]
            kind = "package in current build" if f in names else "package not in current build"
            by_pkg[base][0] += size; by_pkg[base][1] += 1
            top.append((size, name))
        elif head[:4] in (b"\x7fELF", b"MZ\x90\x00", b"\xcf\xfa\xed\xfe"):
            kind = "object or binary"
            top.append((size, "obj"))
        else:
            kind = "other"
            if size > 5_000_000: top.append((size, "other " + repr(head)))
        kinds[kind] += size; counts[kind] += 1
print("== kinds")
for k, v in kinds.most_common(): print(f"{v/1e6:8.0f} MB {counts[k]:6d} {k}")
print("== packages by total size (copies)")
for k, (v, n) in sorted(by_pkg.items(), key=lambda x: -x[1][0])[:30]: print(f"{v/1e6:8.0f} MB {n:4d} {k}")
print("== largest files")
for s, n in sorted(top, reverse=True)[:25]: print(f"{s/1e6:8.1f} MB {n}")
