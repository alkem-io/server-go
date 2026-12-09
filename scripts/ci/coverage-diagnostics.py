"""Report existing coverage evidence after CI failure; never run tests or alter inputs."""

import argparse
from collections import deque
import html
import json
import os
from pathlib import Path


MAX_REPORT = 16000


def clip(text, limit=240):
    text = text.replace("\r", "\\r").replace("\x1b", "\\x1b")
    return text if len(text) <= limit else text[:limit] + " ... [truncated]"


def events(path, issues):
    with path.open(encoding="utf-8", errors="replace") as stream:
        for number, line in enumerate(stream, 1):
            try:
                event = json.loads(line)
                if not isinstance(event, dict):
                    raise ValueError("event is not an object")
            except ValueError as error:
                issues.append(clip(f"{path.name}:{number}: {error}: {line.rstrip()}"))
                continue
            yield event


def diagnose(cache, coverage_outcome):
    paths = sorted(cache.glob("*-cover.json"))
    failures = set()
    issues = deque(maxlen=10)
    output = deque(maxlen=40)
    for path in paths:
        for event in events(path, issues):
            if event.get("Action") == "fail":
                failures.add((event.get("Package", ""), event.get("Test", "")))
    for path in paths:
        for event in events(path, deque(maxlen=0)):
            key = (event.get("Package", ""), event.get("Test", ""))
            if event.get("Action") == "output" and key in failures:
                for line in event.get("Output", "").splitlines():
                    output.append(clip(f"{key[0]} {key[1] or '[package]'}: {line}"))
    names = [f"{package} {test or '[package]'}" for package, test in sorted(failures)]
    lines = [
        "CI coverage failure diagnostics",
        f"make check-coverage outcome: {coverage_outcome or 'not recorded'}",
        "This diagnostic does not change the failed job result or establish a passing run.",
        "Full available inputs and failed-test-names.txt are in the run artifact.",
    ]
    if not paths:
        lines += [
            "No coverage JSON event artifact found; coverage may not have started.",
            "Failures before coverage are only in the original step log.",
        ]
    lines += [f"Recorded failures: {len(names)} (showing at most 40; [package] denotes package failure)"]
    lines += [clip(name) for name in names[:40]]
    if len(names) > 40:
        lines.append("[truncated; complete failure names are in the artifact]")
    if not names:
        lines.append("No fail events recorded; failed test names are unavailable, not proof of success.")
    if issues:
        lines += ["INCOMPLETE JSON diagnostics (last 10 malformed lines; raw input retained):", *issues]
    lines += ["Failing test/package output (last 40 lines, at most 240 characters per line):", *output]
    for path in sorted(cache.glob("*-cover.err")):
        with path.open(encoding="utf-8", errors="replace") as stream:
            tail = deque((clip(line.rstrip()) for line in stream), maxlen=20)
        lines += [f"{path.name} (last 20 stderr lines):", *tail]
    report = "\n".join(lines)
    if len(report) > MAX_REPORT:
        report = report[:MAX_REPORT] + "\n[summary truncated; see run artifact]"
    cache.mkdir(parents=True, exist_ok=True)
    (cache / "failed-test-names.txt").write_text(
        "\n".join(names or ["# Failed test names unavailable; see coverage-diagnostics.md and original step log."]) + "\n",
        encoding="utf-8",
    )
    markdown = "<pre>\n" + html.escape(report) + "\n</pre>\n"
    (cache / "coverage-diagnostics.md").write_text(markdown, encoding="utf-8")
    # Prefix every log line so test output cannot become a workflow command.
    for line in report.splitlines():
        print("coverage diagnostics: " + line)
    if summary := os.environ.get("GITHUB_STEP_SUMMARY"):
        with open(summary, "a", encoding="utf-8") as stream:
            stream.write(markdown)
    return int(bool(issues))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--cache", type=Path, default=Path(".cache"))
    parser.add_argument("--coverage-outcome", default="not recorded")
    args = parser.parse_args()
    raise SystemExit(diagnose(args.cache, args.coverage_outcome))
