#!/usr/bin/env python3
"""Single-source release versioning for etunnel.

- VERSION file is the one truth. `bump-release.py X.Y.Z` stamps EVERY sdk
  manifest (incl. lua rockspec rename) in one atomic pass with per-file
  verification, and fails loudly listing anything it could not update.
- `bump-release.py --check [X.Y.Z]` exits non-zero if any manifest disagrees
  (used by CI as a tag gate: tag vX.Y.Z requires all manifests == X.Y.Z).
"""
import json, pathlib, re, sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
VERSION_FILE = ROOT / "VERSION"

def ver() -> str:
    return VERSION_FILE.read_text().strip()

MANIFESTS = {
    "sdks/node/package.json":       ("json",  "version"),
    "sdks/typescript/package.json": ("json",  "version"),
    "sdks/deno/deno.json":          ("json",  "version"),
    "composer.json":                ("json",  "version"),
    "sdks/php/composer.json":       ("json",  "version"),
    "sdks/rust/Cargo.toml":         ("regex", r'(?m)^version = "[^"]*"'),
    # #337-4 (LOW): keep the hello client strings and Cargo.lock in the stamp
    # chain - they used to drift (etunnel-ts/1.6.11 vs VERSION 1.7.29,
    # Cargo.lock stuck at 1.7.28).
    # hello.version feature: the version now lives in a VERSION const (the
    # client string is derived from it), so the stamp targets the const.
    "sdks/node/etunnel.js":         ("regex",  r"(?m)^const VERSION = '[^']*'"),
    "sdks/typescript/etunnel.ts":   ("regex",  r"(?m)^export const VERSION = '[^']*'"),
    "sdks/deno/etunnel.ts":         ("regex",  r"(?m)^export const VERSION = '[^']*'"),
    "sdks/rust/Cargo.lock":         ("regex",  r'(?m)name = "etunnel"\nversion = "[^"]*"'),
    "sdks/python/pyproject.toml":   ("regex", r'(?m)^version = "[^"]*"'),
    # #419: hello.client version literal must track the package version.
    "sdks/python/etunnel.py":       ("regex", r'(?m)^__version__ = "[^"]*"'),
    # JVM-group hello.version: the SDK version lives in a VERSION const per
    # source file (client string derived from it); stamped like python's.
    "sdks/java/src/main/java/dev/ggcode/Etunnel.java": ("regex", r'(?m)public static final String VERSION = "[^"]*"'),
    "sdks/kotlin/Etunnel.kt":       ("regex", r'(?m)const val VERSION = "[^"]*"'),
    "sdks/scala/Etunnel.scala":     ("regex", r'(?m)val VERSION = "[^"]*"'),
    "sdks/clojure/etunnel.clj":     ("regex", r'(?m)\(def version "[^"]*"\)'),
    "sdks/csharp/Etunnel.cs":       ("regex", r'(?m)public const string Version = "[^"]*"'),
    "sdks/android/src/main/kotlin/Etunnel.kt": ("regex", r'(?m)const val VERSION = "[^"]*"'),
    "sdks/dart/pubspec.yaml":       ("regex", r'(?m)^version: .*$'),
    "sdks/ruby/etunnel.gemspec":    ("regex", r"(?m)s\.version = '[^']*'"),
    "sdks/ruby/lib/etunnel.rb":     ("regex", r"(?m)^\s*VERSION = '[^']*'"),   # hello.version source (#script batch)
    "sdks/php/etunnel.php":         ("regex", r"(?m)const VERSION = '[^']*'"),
    "sdks/perl/etunnel.pl":         ("regex", r"(?m)^our \$VERSION = '[^']*'"),
    "sdks/lua/etunnel.lua":         ("regex", r'(?m)^local VERSION = "[^"]*"'),
    "sdks/dart/lib/etunnel.dart":   ("regex", r"(?m)^const String version = '[^']*'"),
    "sdks/swift/etunnel.swift":     ("regex", r'(?m)^public let etunnelSDKVersion = "[^"]*"'),
    "sdks/csharp/Etunnel.csproj":   ("regex", r"<Version>[^<]*</Version>"),
    # hello.version: the native SDKs report the source constant below (there is
    # no package manifest for C/C++; the HarmonyOS source constant sits next to
    # its oh-package.json5). Keep both in the stamp chain or the hello drifts.
    "sdks/c/etunnel.c":            ("regex", r'(?m)^#define ETUNNEL_VERSION "[^"]*"'),
    "sdks/cpp/etunnel.cpp":        ("regex", r'(?m)^#define ETUNNEL_VERSION "[^"]*"'),
    "sdks/harmonyos/Etunnel.ets":  ("regex", r"(?m)^export const VERSION = '[^']*'"),
    "sdks/java/pom.xml":            ("nth",   ("<version>", 0)),
    "sdks/clojure/pom.xml":         ("nth",   ("<version>", 0)),
    "sdks/elixir/mix.exs":          ("regex", r'version: "[^"]*"'),
    "sdks/perl/Makefile.PL":        ("regex", r"(?m)VERSION\s+=> '[^']*'"),
    "sdks/lua/rockspec":            ("lua",   None),  # file discovered by glob
    "sdks/swift":                   ("tag",   None),  # SPM has no version field
    "sdks/c":                       ("tag",   None),
    "sdks/cpp":                     ("tag",   None),
    "sdks/android/build.gradle.kts": ("gradle", None),  # see ANDROID_* patterns below
    # oh-package.json5 is JSON5: a regex stamp leaves the file's formatting
    # (and any JSON5 syntax) intact instead of json.dumps reformatting it.
    "sdks/harmonyos/oh-package.json5": ("regex", r'(?m)^\s*"version":\s*"[^"]*"'),
    # Go SDK semver advertised in hello.version (server client_outdated gate).
    "sdk/version.go": ("regex", r'(?m)^const Version = "[^"]*"'),
    # Kotlin/Scala on Maven Central (feature: publish-kotlin-scala): the poms are
    # the manifests now (dev.ggcode:etunnel-kotlin / etunnel_2.13 / etunnel_3).
    "sdks/kotlin/pom.xml":         ("nth",   ("<version>", 0)),
    "sdks/scala/pom-2.13.xml":     ("nth",   ("<version>", 0)),
    "sdks/scala/pom-3.xml":        ("nth",   ("<version>", 0)),
    "sdk (go module)":              ("tag",   None),  # versioned by git tags
    # Helm chart: appVersion is the image tag default; keep it on the release.
    "deploy/helm/etunnel/Chart.yaml": ("regex", r'(?m)^appVersion: "[^"]*"'),
}

# Android AAR (#260): the release version lives in two places that must
# agree - the Gradle project version line and the vanniktech coordinates()
# literal. CI's sdk-packages publish-android job greps coordinates() for the
# version it idempotency-checks against Maven Central, so both are stamped
# in one pass; --check fails if either drifts.
ANDROID_VERSION_LINE = r'(?m)^version = "[^"]*"'
ANDROID_COORDS_LINE = r'(?m)coordinates\("dev\.ggcode", "etunnel-android", "[^"]*"\)'

def read_current(path: pathlib.Path, kind, spec):
    if kind == "json":
        return json.loads(path.read_text()).get("version")
    if kind == "regex":
        m = re.search(spec, path.read_text())
        if not m: return None
        return re.search(r"[\d]+\.[\d]+\.[\d]+", m.group(0)).group(0)
    if kind == "nth":
        tag, n = spec
        m = re.search(re.escape(tag) + r"([^<]*)", path.read_text())
        if not m: return None
        s = m.group(1).strip()
        return s if re.fullmatch(r"[\d.]+", s) else None
    if kind == "gradle":
        s = path.read_text()
        got = []
        for pat in (ANDROID_VERSION_LINE, ANDROID_COORDS_LINE):
            m = re.search(pat, s)
            if not m: return None
            got.append(re.search(r"[\d]+\.[\d]+\.[\d]+", m.group(0)).group(0))
        return got[0] if got[0] == got[1] else None
    return "tag"

def stamp_content(text: str, kind, spec, v):
    """Return (new_text, ok) without touching disk (two-phase bump)."""
    if kind == "json":
        d = json.loads(text); d["version"] = v
        return json.dumps(d, indent=2) + "\n", True
    if kind == "regex":
        m = re.search(spec, text)
        if not m: return text, False
        new = re.sub(r"[\d]+\.[\d]+\.[\d]+", v, m.group(0), count=1)
        return text[:m.start()] + new + text[m.end():], True
    if kind == "nth":
        tag, _ = spec
        m = re.search(re.escape(tag) + r"([^<]*)", text)
        if not m: return text, False
        return text[:m.start()] + tag + v + text[m.end():], True
    if kind == "gradle":
        for pat in (ANDROID_VERSION_LINE, ANDROID_COORDS_LINE):
            m = re.search(pat, text)
            if not m: return text, False
            new = re.sub(r"[\d]+\.[\d]+\.[\d]+", v, m.group(0), count=1)
            text = text[:m.start()] + new + text[m.end():]
        return text, True
    return text, True

def bump(v):
    """Two-phase stamp: validate and compute every manifest first, then write.
    A missing pattern can no longer leave a half-stamped tree."""
    plan = []          # (path, new_text)
    lua_plan = None    # (old_path, new_path, new_text)
    errors = []
    for name, (kind, spec) in MANIFESTS.items():
        if kind == "lua":
            rocks = sorted((ROOT / "sdks/lua").glob("*.rockspec"))
            if len(rocks) != 1:
                errors.append(f"lua: expected exactly 1 rockspec, found {[r.name for r in rocks]}")
                continue
            cur = rocks[0]
            body = cur.read_text()
            body = re.sub(r'(?m)^version = "[^"]*"', f'version = "{v}-1"', body, count=1)
            # #417 E28: stamp source.tag too, or luarocks fetches a stale tree.
            stamped = re.sub(r'(?m)^(\s*)tag = "v[^"]*"', rf'\1tag = "v{v}"', body, count=1)
            if stamped == body and f'tag = "v{v}"' not in body:
                errors.append(f"lua: {cur.name} has no source.tag to stamp")
                continue
            newp = cur.with_name(f"ggcode.etunnel-{v}-1.rockspec")
            lua_plan = (cur, newp, stamped)
            continue
        p = ROOT / name
        if kind in ("tag", "jar"):
            print(f"  {name}: {kind}-versioned (git tag / shared artifact)")
            continue
        if not p.exists():
            errors.append(f"{name}: file missing"); continue
        new_text, ok = stamp_content(p.read_text(), kind, spec, v)
        if not ok:
            errors.append(f"{name}: pattern not found"); continue
        plan.append((p, new_text))
    if lua_plan is None:
        errors.append("lua: rockspec not processed")
    if errors:
        print("FAILED entries (nothing written):\n  " + "\n  ".join(errors)); sys.exit(1)

    # Write phase with rollback: on a write error, restore every file we
    # already touched so a failed release never leaves a mixed tree.
    written = []  # (path, original_text)
    try:
        for p, new_text in plan:
            original = p.read_text()
            p.write_text(new_text)
            written.append((p, original))
            got = read_current(p, MANIFESTS[str(p.relative_to(ROOT))][0], MANIFESTS[str(p.relative_to(ROOT))][1])
            if got != v:
                raise RuntimeError(f"{p.relative_to(ROOT)}: stamped but readback={got}")
            print(f"  {p.relative_to(ROOT)}: {v}")
        if lua_plan:
            cur, newp, body = lua_plan
            original = cur.read_text()
            newp.write_text(body)
            if newp != cur:
                cur.unlink()
            import subprocess
            r = subprocess.run(["git", "add", "--", str(newp), str(cur)], cwd=ROOT)
            if r.returncode != 0:
                raise RuntimeError("lua: rockspec staged failed (git add)")
            written.append((cur, original))
            print(f"  lua: {newp.name}")
    except Exception as e:
        for p, original in reversed(written):
            try:
                p.write_text(original)
            except OSError:
                pass
        print(f"FAILED while writing: {e}\n  all written files were restored; nothing else changed")
        sys.exit(1)
    VERSION_FILE.write_text(v + "\n")
    append_changelog(v)
    print(f"VERSION -> {v} ; all manifests verified in one pass")

def check(expect=None):
    v = expect or ver()
    bad = []
    if expect and ver() != expect:
        bad.append(f"VERSION: {ver()} (want {expect})")
    for name, (kind, spec) in MANIFESTS.items():
        if kind in ("tag", "jar"):
            continue
        if kind == "lua":
            rocks = sorted((ROOT / "sdks/lua").glob("*.rockspec"))
            if len(rocks) != 1 or v not in rocks[0].name:
                bad.append(f"lua: {([r.name for r in rocks])} want *{v}*")
            elif not re.search(r'(?m)^\s*tag = "v' + re.escape(v) + r'"', rocks[0].read_text()):
                bad.append(f"lua: {rocks[0].name} source.tag != v{v} (rock would fetch a stale tree)")
            continue
        p = ROOT / name
        if not p.exists():
            bad.append(f"{name}: missing"); continue
        got = read_current(p, kind, spec)
        if got != v:
            bad.append(f"{name}: {got} (want {v})")
    if bad:
        print("VERSION MISMATCH:\n  " + "\n  ".join(bad)); sys.exit(1)
    print(f"all versioned manifests == {v}")

def append_changelog(version: str) -> None:
    """Insert a skeleton '## vX.Y.Z — date' entry so the log never goes stale (#168).

    Best-effort: if CHANGELOG.md is missing or git is unavailable, bumping
    still proceeds (releases must not block on docs); CI or the author fills
    the body in a follow-up.
    """
    import datetime, re, subprocess
    path = ROOT / "CHANGELOG.md"
    if not path.exists():
        return
    try:
        with open(path, "r", encoding="utf-8") as f:
            content = f.read()
    except OSError:
        return
    if f"## v{version}" in content:
        return  # already recorded
    try:
        date = (
            subprocess.run(
                ["git", "log", "-1", "--format=%as"], cwd=ROOT,
                capture_output=True, text=True, check=True,
            ).stdout.strip()
            or datetime.date.today().isoformat()
        )
    except Exception:
        date = datetime.date.today().isoformat()
    entry = f"## v{version} — {date}\n\n- (fill in)\n\n"
    content = re.sub(r"(# Changelog\n\n)", r"\1" + entry, content, count=1)
    with open(path, "w", encoding="utf-8") as f:
        f.write(content)


if __name__ == "__main__":
    if len(sys.argv) < 2 or sys.argv[1] in ("-h", "--help"):
        print(__doc__)
        print("usage: bump-release.py X.Y.Z   |  bump-release.py --check [X.Y.Z]")
        sys.exit(0 if len(sys.argv) >= 2 else 2)
    if sys.argv[1] == "--check":
        check(sys.argv[2] if len(sys.argv) > 2 else None)
    elif not re.fullmatch(r"v?[\d]+\.[\d]+\.[\d]+", sys.argv[1]):
        # guards against stamping arbitrary words (an early "--help" probe
        # corrupted every JSON manifest before this guard existed)
        print(f"refusing to stamp {sys.argv[1]!r}: not a semantic version"); sys.exit(2)
    else:
        bump(sys.argv[1].lstrip("v"))
