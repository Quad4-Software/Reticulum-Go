#!/usr/bin/env python3
# Generate .forgejo/workflows/ from .github/workflows/.
#
# The Forgejo runner clones every referenced action before evaluating step
# conditions, and several GitHub-only actions (step-security/harden-runner,
# dorny/paths-filter) are not mirrored where Forgejo runners resolve actions.
# Workflows that run on the forge therefore cannot reference those actions at
# all. The transforms here strip the offending steps; jobs that cannot run
# off GitHub already carry a job-level server_url condition, which the
# runner evaluates before any clone, so they skip cleanly.
#
# GitHub-only workflows (codeql, scorecard, dependency-review) are not
# copied: their actions only exist to talk to the GitHub API.
#
# Usage: gen-forgejo-workflows.py [--check]
#   --check   verify .forgejo/workflows is in sync, exit 1 when stale

import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent.parent
SRC = ROOT / ".github" / "workflows"
DST = ROOT / ".forgejo" / "workflows"

# GitHub-bound workflows: meaningless or unrunnable on any other forge.
# codeql/scorecard/dependency-review talk to the GitHub API. The release
# pipeline publishes to GitHub Releases with attestations, and
# selfcheck-android needs the emulator runner action, none of which are
# mirrored where Forgejo runners resolve actions.
SKIP_FILES = {
    "codeql.yml",
    "scorecard.yml",
    "dependency-review.yml",
    "publish.yml",
    "preview-release.yml",
    "release-assets.yml",
    "selfcheck-android.yml",
}

# Step names removed in the forge variants. harden-runner only instruments
# GitHub-hosted runners and is not mirrored; paths-filter is not mirrored
# and ci.yml has a fallback step that treats everything as changed.
DROP_STEPS = {"Harden runner", "Detect changed paths"}

# Actions stripped wherever they appear: the runner resolves them against
# the instance-local mirror, which does not carry them, and the clone fails
# before any step condition is evaluated. Artifact uploads are diagnostics;
# nothing in the forge-included workflows downloads them.
DROP_USES_RE = re.compile(
    r"^\s+uses: (actions/upload-artifact|actions/download-artifact)(@|\s|$)",
    re.MULTILINE,
)

HEADER = """\
# GENERATED from .github/workflows/{name} by scripts/ci/gen-forgejo-workflows.py.
# Do not edit by hand; edit the source and regenerate.
#
"""

STEP_RE = re.compile(r"^      - ")
BLOCK_END_RE = re.compile(r"^(    [a-z_]+:|  [a-z0-9-]+:|[^\s#])")


def strip_steps(text: str, names: set, path: str) -> str:
    lines = text.splitlines(keepends=True)
    out = []
    i = 0
    while i < len(lines):
        line = lines[i]
        m = re.match(r"^      - name: (.+?)\s*$", line)
        if m:
            # collect the whole step block first so uses-based drops work
            # even when the step name does not give the action away
            j = i + 1
            while j < len(lines) and not STEP_RE.match(lines[j]) and not BLOCK_END_RE.match(lines[j]):
                j += 1
            block = "".join(lines[i:j])
            if m.group(1) in names or DROP_USES_RE.search(block):
                i = j
                continue
        out.append(line)
        i += 1
    return "".join(out)


def generate() -> dict:
    result = {}
    for src in sorted(SRC.glob("*.yml")):
        if src.name in SKIP_FILES:
            continue
        text = src.read_text()
        before = text
        text = strip_steps(text, DROP_STEPS, src.name)
        for line in text.splitlines():
            if re.match(r"^\s*uses: (step-security/harden-runner|dorny/paths-filter|actions/upload-artifact|actions/download-artifact)", line):
                raise SystemExit(f"{src.name}: ungated reference survived the transform: {line.strip()}")
        if text == before and src.name in ("zizmor.yml", "security.yml", "ci.yml"):
            raise SystemExit(f"{src.name}: transform was a no-op, structure must have changed")
        result[src.name] = HEADER.format(name=src.name) + text
    return result


def main() -> int:
    want = generate()
    if "--check" in sys.argv:
        stale = []
        have = {p.name: p.read_text() for p in DST.glob("*.yml")} if DST.is_dir() else {}
        for name, text in want.items():
            if have.get(name) != text:
                stale.append(name)
        for name in have:
            if name not in want:
                stale.append(name + " (stray)")
        if stale:
            print("gen-forgejo-workflows: .forgejo/workflows is STALE: " + ", ".join(sorted(stale)), file=sys.stderr)
            print("fix with: python3 scripts/ci/gen-forgejo-workflows.py and commit the result", file=sys.stderr)
            return 1
        print("gen-forgejo-workflows: .forgejo/workflows is in sync")
        return 0
    DST.mkdir(parents=True, exist_ok=True)
    for p in DST.glob("*.yml"):
        if p.name not in want:
            p.unlink()
    for name, text in want.items():
        (DST / name).write_text(text)
    print(f"generated {len(want)} forge workflows")
    return 0


if __name__ == "__main__":
    sys.exit(main())
