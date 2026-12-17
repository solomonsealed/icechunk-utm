"""Summarizes a `go test -v` log of these tests for a CI job's page, in Markdown:
the result, what each test recorded with t.Attr (the versions it used and how
much it compared), and the first failure. Run by .github/workflows/ci.yml, which
keeps the whole log as an artifact.

    python3 consistency/summary.py <log> <title> <step outcome> [<label>=<value> ...]

The result is the step's outcome, unless the log stops before go test's result
for the package or before the end of a test it started: then it is incomplete.
It exits 1 if the step succeeded but the log doesn't say so.
"""
import html
import re
import sys

START = re.compile(r"=== (?:RUN|CONT|NAME) +(\S+)$")
ATTR = re.compile(r"=== ATTR +(\S+) (\S+) (.*)$")
END = re.compile(r" *--- (PASS|FAIL|SKIP): (\S+) \(")
PACKAGE = re.compile(r"(ok +|FAIL)\t\S+")
COLOUR = re.compile(r"\x1b\[[0-9;]*m")
SHOWN = 40


def parse(lines):
    """Returns the tests in the order they started, each with its result, the
    attributes it recorded and its output, and go test's result for the package."""
    tests, current, package = {}, None, None

    def test(name):
        return tests.setdefault(name, {"result": None, "attrs": [], "output": []})

    for line in lines:
        if m := START.match(line):
            current = m[1]
            test(current)
        elif m := ATTR.match(line):
            test(m[1])["attrs"].append((m[2], m[3]))
        elif m := END.match(line):
            test(m[2])["result"] = m[1]
            current = None
        elif m := PACKAGE.match(line):
            package = m[1].strip()
        elif current and not line.startswith("=== PAUSE"):
            test(current)["output"].append(line)
    return tests, package


def cell(s):
    return html.escape(s, quote=False).replace("|", "\\|")


def fenced(lines):
    fence = "`" * max(3, 1 + max((len(r) for line in lines for r in re.findall("`+", line)), default=0))
    return [fence + "text", *lines, fence]


def main(path, title, outcome, *labels):
    try:
        with open(path, errors="replace") as f:
            lines = COLOUR.sub("", f.read()).splitlines()
    except FileNotFoundError:
        lines = None
    tests, package = parse(lines or [])
    unfinished = [name for name, t in tests.items() if t["result"] is None]
    failed = [name for name, t in tests.items() if t["result"] == "FAIL"]
    leaves = [name for name in failed if not any(other.startswith(name + "/") for other in failed)]

    if lines is None or package is None or unfinished:
        result = "incomplete"
    elif outcome == "success" and package == "ok":
        result = "passed"
    else:
        result = "failed"

    out = [f"### {title}: {result}", ""]
    out += [f"- {label.partition('=')[0]}: {label.partition('=')[2]}" for label in labels]
    if lines is None:
        out.append(f"- log: none, as the step's outcome was {outcome}")
    elif package is None:
        out.append(f"- log: stops after {len(lines)} lines, before go test's result")
    if unfinished:
        out.append(f"- unfinished: {', '.join(unfinished)}")
    out.append("")

    if tests:
        out += ["| Test | Result | Recorded |", "| --- | --- | --- |"]
        for name, t in tests.items():
            recorded = "<br>".join(cell(f"{k}: {v}") for k, v in t["attrs"])
            out.append(f"| {cell(name)} | {(t['result'] or 'unfinished').lower()} | {recorded} |")
        out.append("")

    if result != "passed" and lines:
        if leaves and tests[leaves[0]]["output"]:
            heading, shown = f"First failure, {leaves[0]}:", tests[leaves[0]]["output"]
        else:
            panic = next((i for i, line in enumerate(lines) if line.startswith("panic: ")), None)
            heading, shown = ("End of the log:", lines[-SHOWN:]) if panic is None else ("From the panic:", lines[panic:])
        out += [heading, "", *fenced(shown[:SHOWN])]
        if len(shown) > SHOWN:
            out.append(f"{len(shown) - SHOWN} more lines in the log.")

    print("\n".join(out))
    return 1 if outcome == "success" and result != "passed" else 0


if __name__ == "__main__":
    if len(sys.argv) < 4:
        sys.exit(__doc__)
    sys.exit(main(*sys.argv[1:]))
