"""Complete the coverage profiles of a CI run that did not run every test shard.

usage: coverage_carry.py <dir of this run's profiles> <JSON list of the shards that ran> [<stored dir> <base sha>]

tools/gates/select_tests.py runs a shard only when the change since the base commit can affect its tests. For every
other shard this writes the profile the base run stored, without the blocks of files that differ between the base and
HEAD: their positions are no longer true, and no test of a shard that was not selected is built from them. A profile
that ran is rewritten with one line per block, which is what the next run carries. Afterwards the directory holds one
profile per shard, as scripts/ci/check.sh coverage expects, and a develop run uploads it as `base-coverage`.

It fails when a selected shard has no profile, when a shard that was not selected has one, or when a stored profile
is missing: a missing result is never read as a passed one.
"""
import json
import os
import subprocess
import sys

from select_tests import MODULE, SHARDS


def read(path):
    """Returns {(file, range): (statements, hits)}, a block covered when any line of it is."""
    blocks = {}
    with open(path, encoding="utf-8") as lines:
        for line in lines:
            if line.startswith("mode:"):
                continue
            name, rest = line.split(":", 1)
            span, statements, hits = rest.split()
            prior = blocks.get((name, span))
            blocks[(name, span)] = (int(statements), max(int(hits), prior[1] if prior else 0))
    return blocks


def write(path, blocks):
    with open(path, "w", encoding="utf-8") as out:
        out.write("mode: atomic\n")
        for (name, span), (statements, hits) in sorted(blocks.items()):
            out.write(f"{name}:{span} {statements} {hits}\n")


def carry(blocks, changed):
    """The stored blocks that still describe HEAD: those of files outside `changed` (repository paths)."""
    return {key: value for key, value in blocks.items() if key[0].removeprefix(MODULE) not in changed}


def complete(fresh, ran, stored, changed):
    unknown = set(ran) - set(SHARDS)
    if unknown:
        raise ValueError(f"unknown shards {sorted(unknown)}")
    profiles = {}  # read every profile before writing one: a failure leaves the directory as it was
    for shard in SHARDS:
        path = os.path.join(fresh, f"{shard}-cover.out")
        if shard in ran:
            profiles[path] = read(path)
        elif os.path.exists(path):
            raise ValueError(f"{shard} was not selected but has a profile")
        elif stored is None:
            raise ValueError(f"{shard} did not run and there is no stored run to carry it from")
        else:
            blocks = read(os.path.join(stored, f"{shard}-cover.out"))
            profiles[path] = carry(blocks, changed)
            print(f"coverage: {shard} carried from the stored run "
                  f"({len(blocks) - len(profiles[path])} blocks of changed files left out)")
    for path, blocks in profiles.items():
        write(path, blocks)


def main(args):
    if len(args) not in (2, 4):
        print(__doc__, file=sys.stderr)
        return 2
    stored, changed = None, set()
    try:
        if len(args) == 4:
            stored = args[2]
            raw = subprocess.check_output(["git", "diff", "--name-only", "-z", "--no-renames", args[3], "HEAD"])
            changed = set(raw.decode("utf-8").split("\0")) - {""}
        os.makedirs(args[0], exist_ok=True)
        complete(args[0], json.loads(args[1]), stored, changed)
    except (OSError, ValueError, subprocess.CalledProcessError) as error:
        print(f"coverage: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
