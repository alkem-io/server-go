#!/usr/bin/env python3
"""Union native binary-witness coverage into the unit profile, fail closed on foreign blocks.

Invariant: a witness must be built from the gated source/tags, so every block it reports
exists in the unit profile. The unit profile instruments the active packages under `internal/`, `cmd/` and `migrations/`. It
lists every block its test binaries link, including 0-count blocks. A block outside that
profile has a (file, range) the gated tree never produced; merging it would count statements
that are not in the tree, so it is rejected instead.

Duplicate (file, range) lines are the same block measured by different test binaries
(`-coverpkg` repeats a block once per binary): union them by the maximum covered count, never
sum them or let the last copy win.

Usage:
  coverage_merge.py UNIT_PROFILE [--check | --packages JSON_LIST] [--binary BINARY_PROFILE]

--packages reports only the listed package directories, for a run that ran only the tests that link them
(tools/gates/select_tests.py); the baseline needs every test and is not applied.

Exit status: 0 ok, 1 stale/incompatible profile or below baseline, 2 usage.
"""
import collections
import json
import os
import sys


def parse_profile(path):
    """Parse a coverage profile, unioning duplicate blocks by their maximum coverage."""
    blocks = {}
    with open(path) as handle:
        for line in handle:
            if line.startswith("mode"):
                continue
            filename, rest = line.split(":", 1)
            rng, count, covered = rest.split()[:3]
            key = (filename, rng)
            count, covered = int(count), int(covered)
            prior = blocks.get(key)
            if prior is not None and prior[0] != count:
                raise ValueError(f"incompatible statement counts for {filename}:{rng}")
            blocks[key] = (count, max(covered, prior[1]) if prior else covered)
    return blocks


def union(unit, binary):
    """Return the union of unit and binary blocks, or raise ValueError.

    Raises when a binary block has no (file, range) in the unit profile (foreign/stale
    witness) or when the two profiles disagree on a block's statement count.
    """
    foreign = sorted(key for key in binary if key not in unit)
    if foreign:
        sample = ", ".join(f"{name}:{rng}" for name, rng in foreign[:3])
        raise ValueError(
            "binary witness not built from the gated source/tags — rebuild at this head "
            f"({len(foreign)} block(s) outside the unit profile, e.g. {sample})"
        )
    blocks = dict(unit)
    for key, (count, covered) in binary.items():
        prior = blocks.get(key)
        if prior is not None and prior[0] != count:
            raise ValueError(f"incompatible statement counts for {key[0]}:{key[1]}")
        blocks[key] = (count, max(covered, prior[1]) if prior else covered)
    return blocks


def generated(filename):
    return (
        "/sqlc/" in filename
        or "/generated/" in filename
        or filename.endswith(".gen.go")
        or filename.endswith("/models_gen.go")
        or "registry.gen" in filename
        or "/exec/" in filename
    )


def report(blocks, mode, only=None):
    if only is not None:
        blocks = {key: value for key, value in blocks.items() if package_of(key[0]) in only}
    totals = collections.Counter()
    covered = collections.Counter()
    package_totals = collections.Counter()
    package_covered = collections.Counter()
    for (filename, _), (count, hits) in blocks.items():
        kind = "generated" if generated(filename) else "handwritten"
        totals[kind] += count
        covered[kind] += count if hits else 0
        if kind == "handwritten":
            package = package_of(filename)
            package_totals[package] += count
            package_covered[package] += count if hits else 0
    handwritten = 100 * covered["handwritten"] / max(1, totals["handwritten"])
    print(
        f"coverage: handwritten {handwritten:.1f}% "
        f"({covered['handwritten']}/{totals['handwritten']} statements"
        f"{'' if only is None else f' of the {len(only)} packages this change touches'}); "
        f"generated excluded ({totals['generated']} statements)"
    )
    for package in sorted(package_totals, key=lambda p: package_covered[p] / package_totals[p]):
        print(f"  {100 * package_covered[package] / package_totals[package]:5.1f}%  "
              f"{package_totals[package]:6d}  {package}")
    if mode == "--check":
        base = float(open("coverage.baseline").read().strip())
        target = 95.0
        if handwritten + 0.05 < base:
            print(
                f"coverage: FAIL — handwritten {handwritten:.1f}% is below the committed "
                f"baseline {base:.1f}% (target {target:.0f}%)"
            )
            return 1
        print(
            f"coverage: ok — baseline {base:.1f}%, target {target:.0f}% "
            "(ratchet: raise coverage.baseline when a slice lands)"
        )
    return 0


def package_of(filename):
    return os.path.dirname(filename).split("server-go/")[-1]


def merge_files(unit_path, binary_path, mode, only=None):
    unit = parse_profile(unit_path)
    blocks = unit
    if binary_path:
        blocks = union(unit, parse_profile(binary_path))
        with open(unit_path, "w") as merged:
            merged.write("mode: atomic\n")
            for (filename, rng), (count, hits) in sorted(blocks.items()):
                merged.write(f"{filename}:{rng} {count} {hits}\n")
    return report(blocks, mode, only)


def main(argv):
    if not argv or argv[0].startswith("-"):
        print(__doc__, file=sys.stderr)
        return 2
    unit_path = argv[0]
    mode = ""
    binary_path = ""
    only = None
    rest = argv[1:]
    while rest:
        arg = rest.pop(0)
        if arg == "--check":
            mode = "--check"
        elif arg == "--binary" and rest:
            binary_path = rest.pop(0)
        elif arg == "--packages" and rest:
            only = set(json.loads(rest.pop(0)))
        else:
            print(f"coverage_merge: unknown argument {arg}", file=sys.stderr)
            return 2
    try:
        return merge_files(unit_path, binary_path, mode, only)
    except ValueError as err:
        print(f"coverage: {err}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
