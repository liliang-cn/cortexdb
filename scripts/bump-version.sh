#!/usr/bin/env bash
# Bump or verify the CortexDB release version across all manifests, lockfiles,
# docs, and version.go from a single entry point.
#
# Usage:
#   ./scripts/bump-version.sh --check
#   ./scripts/bump-version.sh 2.186.0 [--date YYYY-MM-DD] [--headline-en "..."] [--headline-zh "..."]
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
exec python3 - "$ROOT" "$@" <<'PY'
import datetime as dt
import html
import json
import os
import re
import sys

root = sys.argv[1]
args = sys.argv[2:]

SEMVER_RE = re.compile(r"^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$")

SINGLE_VERSION_JSON_FILES = [
    "plugins/cortexdb/.claude-plugin/plugin.json",
    "plugins/cortexdb/.codex-plugin/plugin.json",
    "plugins/cortexdb/.antigravity-plugin/plugin.json",
    "plugins/cortexdb/.grok-plugin/plugin.json",
    "plugins/cortexdb/.cursor-plugin/plugin.json",
    "plugins/cortexdb-live/.claude-plugin/plugin.json",
    "plugins/dsh-cortexdb-memory/package.json",
    "plugins/pi-cortexdb/package.json",
    "plugins/obsidian-cortexdb/manifest.json",
    "plugins/obsidian-cortexdb/package.json",
]

MARKETPLACE_JSON_FILES = [
    ".claude-plugin/marketplace.json",
    ".cursor-plugin/marketplace.json",
    ".grok-plugin/marketplace.json",
]

PACKAGE_LOCK_FILES = [
    "plugins/dsh-cortexdb-memory/package-lock.json",
    "plugins/obsidian-cortexdb/package-lock.json",
]


def path_of(rel: str) -> str:
    return os.path.join(root, rel)


def read_text(rel: str) -> str:
    with open(path_of(rel), "r", encoding="utf-8") as fh:
        return fh.read()


def write_text(rel: str, content: str) -> None:
    with open(path_of(rel), "w", encoding="utf-8") as fh:
        fh.write(content)


def read_go_version() -> str:
    text = read_text("version.go")
    m = re.search(r'const\s+Version\s*=\s*"([^"]+)"', text)
    if not m:
        raise SystemExit("error: could not parse Version from version.go")
    return m.group(1)


def check_all() -> int:
    expected = read_go_version()
    errors: list[str] = []

    for rel in SINGLE_VERSION_JSON_FILES:
        data = json.loads(read_text(rel))
        got = data.get("version")
        if got != expected:
            errors.append(f"{rel}: version={got!r}, want {expected!r}")

    for rel in MARKETPLACE_JSON_FILES:
        data = json.loads(read_text(rel))
        plugins = data.get("plugins", [])
        if not plugins:
            errors.append(f"{rel}: no plugins array found")
        for p in plugins:
            got = p.get("version")
            if got != expected:
                errors.append(f"{rel} ({p.get('name')}): version={got!r}, want {expected!r}")

    for rel in PACKAGE_LOCK_FILES:
        data = json.loads(read_text(rel))
        if data.get("version") != expected:
            errors.append(f"{rel}: top-level version={data.get('version')!r}, want {expected!r}")
        root_pkg = data.get("packages", {}).get("", {})
        if root_pkg.get("version") != expected:
            errors.append(f"{rel}: packages[''].version={root_pkg.get('version')!r}, want {expected!r}")

    # Docs & README references
    dsh_readme = read_text("plugins/dsh-cortexdb-memory/README.md")
    m = re.search(r"#v([0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?)&path:/plugins/dsh-cortexdb-memory", dsh_readme)
    if not m or m.group(1) != expected:
        errors.append(f"plugins/dsh-cortexdb-memory/README.md: pin={m.group(1) if m else None!r}, want {expected!r}")

    llms = read_text("docs/llms.txt")
    m = re.search(r"Latest version: v([0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?)", llms)
    if not m or m.group(1) != expected:
        errors.append(f"docs/llms.txt: latest={m.group(1) if m else None!r}, want {expected!r}")

    for rel in ("docs/index.html", "docs/zh/index.html"):
        html = read_text(rel)
        found = set(re.findall(r'"(?:version|softwareVersion)"\s*:\s*"([^"]+)"', html))
        found.update(re.findall(r"releases/tag/v([0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?)", html))
        found.update(re.findall(r"·\s*v([0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?)", html))
        found.update(re.findall(r"<dd>v([0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?)", html))
        if found != {expected}:
            errors.append(f"{rel}: versions={sorted(found)!r}, want [{expected!r}]")

    if errors:
        print("Version consistency check FAILED:", file=sys.stderr)
        for e in errors:
            print(f"  - {e}", file=sys.stderr)
        return 1

    print(f"OK: all 20 version files match v{expected}")
    return 0


def replace_json_version_lines(text: str, old: str, new: str) -> str:
    # Preserve exact formatting/key order by targeting JSON `"version": "<old>"` values.
    pattern = re.compile(r'("version"\s*:\s*")' + re.escape(old) + r'(")')
    updated, count = pattern.subn(rf"\g<1>{new}\2", text)
    if count == 0:
        raise SystemExit(f"error: no version {old!r} replaced")
    return updated


def bump_all(new_ver: str, date_str: str, headline_en: str | None, headline_zh: str | None) -> int:
    new_ver = new_ver.lstrip("v")
    if not SEMVER_RE.match(new_ver):
        raise SystemExit(f"error: invalid semver {new_ver!r}")

    old_ver = read_go_version()
    d = dt.date.fromisoformat(date_str)
    en_short = f"{d.day} {d.strftime('%b %Y')}"
    en_long = f"{d.day} {d.strftime('%B %Y')}"
    zh_date = f"{d.year} 年 {d.month} 月 {d.day} 日"

    # 1. version.go
    vg = read_text("version.go")
    vg_new, n = re.subn(r'(const\s+Version\s*=\s*")[^"]+(")', rf"\g<1>{new_ver}\2", vg, count=1)
    if n != 1:
        raise SystemExit("error: failed to update version.go")
    write_text("version.go", vg_new)

    # 2. All plugin/marketplace/package/lock JSON files
    for rel in SINGLE_VERSION_JSON_FILES + MARKETPLACE_JSON_FILES + PACKAGE_LOCK_FILES:
        text = read_text(rel)
        if old_ver == new_ver:
            continue
        write_text(rel, replace_json_version_lines(text, old_ver, new_ver))

    # 3. plugins/dsh-cortexdb-memory/README.md
    dsh = read_text("plugins/dsh-cortexdb-memory/README.md")
    dsh = re.sub(
        r"#v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(&path:/plugins/dsh-cortexdb-memory)",
        rf"#v{new_ver}\1",
        dsh,
    )
    write_text("plugins/dsh-cortexdb-memory/README.md", dsh)

    # 4. docs/llms.txt
    llms = read_text("docs/llms.txt")
    llms = re.sub(
        r"Latest version: v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)? \([0-9]{4}-[0-9]{2}-[0-9]{2}\)\.",
        f"Latest version: v{new_ver} ({date_str}).",
        llms,
    )
    write_text("docs/llms.txt", llms)

    # 5. docs/index.html
    en_html = read_text("docs/index.html")
    en_html = re.sub(r'("(?:version|softwareVersion)"\s*:\s*")[^"]+(")', rf"\g<1>{new_ver}\2", en_html)
    en_html = re.sub(r'("dateModified"\s*:\s*")[^"]+(")', rf"\g<1>{date_str}\2", en_html)
    en_html = re.sub(r"(releases/tag/v)[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?", rf"\g<1>{new_ver}", en_html)
    if headline_en:
        safe_en = html.escape(headline_en, quote=False)
        en_html = re.sub(
            r'(<span class="dot"></span>)v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)? · [^<]+(</a>)',
            lambda m: f"{m.group(1)}v{new_ver} · {safe_en}{m.group(2)}",
            en_html,
        )
    else:
        en_html = re.sub(
            r'(<span class="dot"></span>)v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?( · )',
            rf"\g<1>v{new_ver}\2",
            en_html,
        )
    en_html = re.sub(
        r'(<dt>Latest</dt><dd>)v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)? · <time datetime="[^"]+">[^<]+</time>(</dd>)',
        rf'\g<1>v{new_ver} · <time datetime="{date_str}">{en_short}</time>\2',
        en_html,
    )
    en_html = re.sub(
        r'(<span>Updated )<time datetime="[^"]+">[^<]+</time> · v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(</span>)',
        rf'\g<1><time datetime="{date_str}">{en_long}</time> · v{new_ver}\2',
        en_html,
    )
    write_text("docs/index.html", en_html)

    # 6. docs/zh/index.html
    zh_html = read_text("docs/zh/index.html")
    zh_html = re.sub(r'("(?:version|softwareVersion)"\s*:\s*")[^"]+(")', rf"\g<1>{new_ver}\2", zh_html)
    zh_html = re.sub(r'("dateModified"\s*:\s*")[^"]+(")', rf"\g<1>{date_str}\2", zh_html)
    zh_html = re.sub(r"(releases/tag/v)[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?", rf"\g<1>{new_ver}", zh_html)
    if headline_zh:
        safe_zh = html.escape(headline_zh, quote=False)
        zh_html = re.sub(
            r'(<span class="dot"></span>)v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)? · [^<]+(</a>)',
            lambda m: f"{m.group(1)}v{new_ver} · {safe_zh}{m.group(2)}",
            zh_html,
        )
    else:
        zh_html = re.sub(
            r'(<span class="dot"></span>)v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?( · )',
            rf"\g<1>v{new_ver}\2",
            zh_html,
        )
    zh_html = re.sub(
        r'(<dt>最新版本</dt><dd>)v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)? · <time datetime="[^"]+">[^<]+</time>(</dd>)',
        rf'\g<1>v{new_ver} · <time datetime="{date_str}">{zh_date}</time>\2',
        zh_html,
    )
    zh_html = re.sub(
        r'(<span>更新于 )<time datetime="[^"]+">[^<]+</time> · v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(</span>)',
        rf'\g<1><time datetime="{date_str}">{zh_date}</time> · v{new_ver}\2',
        zh_html,
    )
    write_text("docs/zh/index.html", zh_html)

    print(f"Bumped v{old_ver} -> v{new_ver} ({date_str})")
    return check_all()


def usage() -> None:
    print(
        "Usage:\n"
        "  scripts/bump-version.sh --check\n"
        "  scripts/bump-version.sh <X.Y.Z> [--date YYYY-MM-DD] [--headline-en TEXT] [--headline-zh TEXT]",
        file=sys.stderr,
    )


if not args or args[0] in ("-h", "--help"):
    usage()
    sys.exit(0 if args else 2)

if args[0] == "--check":
    sys.exit(check_all())

version = args[0]
date_str = dt.date.today().isoformat()
headline_en = None
headline_zh = None

i = 1
while i < len(args):
    flag = args[i]
    if flag in ("--date", "--headline-en", "--headline-zh") and i + 1 < len(args):
        val = args[i + 1]
        if flag == "--date":
            date_str = val
        elif flag == "--headline-en":
            headline_en = val
        elif flag == "--headline-zh":
            headline_zh = val
        i += 2
    else:
        print(f"error: unknown argument {flag!r}", file=sys.stderr)
        usage()
        sys.exit(2)

sys.exit(bump_all(version, date_str, headline_en, headline_zh))
PY
