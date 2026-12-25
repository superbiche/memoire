#!/usr/bin/env -S python3 -I
# SPDX-License-Identifier: MIT
# Copyright (C) 2026 Michel Tomas
"""No Memoire entry point may import code from the caller's working directory.

Hooks and helpers run inside whatever repository the operator is working in, so
a `secrets.py` or `sitecustomize.py` there must never be loaded. Two halves:

  Inventory   every Python and Node invocation in the checkout, new files
              included, is isolated: `python3 -I`, first option, always. An
              occurrence the guard does not recognise is a failure.
  Isolation   each runtime entry point does its real job from a directory full
              of decoy modules, under every PYTHONPATH that can name that
              directory, and no decoy runs. A new entry point that calls Python
              has to be added to COVERED, with its case.

Disposable state only: every child gets a constructed environment and a scratch
HOME and MEMOIRE_HOME.
"""

import ast
import functools
import json
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[2]
SCRIPTS = ROOT / "scripts"
BENCH = ROOT / "bench" / "derive"
SHEBANG = "#!/usr/bin/env -S python3 -I"
# None: unset. An empty PYTHONPATH item names the working directory.
PYTHONPATHS = (None, "", ".", ":/nonexistent")
DECOYS = """argparse benchlib datetime fcntl hashlib http json pack pathlib re
secrets shim shutil signal site sitecustomize socket subprocess tempfile
traceback typing unicodedata urllib usercustomize uuid""".split()
NODE_DECOYS = "child_process crypto fs os path url".split()

# Runtime files that call Python or are Python -> the case that runs them.
COVERED = {
    "Makefile": "static: recipes run the scripts below",
    "scripts/token-rotate.sh": "test_token_rotate",
    "scripts/memoire-capture-acpx-tick.sh": "test_acpx_tick_and_adapter",
    "scripts/memoire-capture-acpx.sh": "test_acpx_tick_and_adapter",
    "scripts/memoire-subagent-context-codex.sh": "test_codex_subagent_context",
    "scripts/memoire-codex-parent.py": "test_codex_subagent_context",
    "scripts/memoire-coverage.py": "test_coverage",
    "scripts/memoire-attribute-claude.sh": "test_attribute_claude",
    "scripts/memoire-attribute-claude.py": "test_attribute_claude",
    "bench/derive/benchlib.py": "test_bench_tools",
    "bench/derive/freeze.py": "test_bench_tools",
    "bench/derive/incumbent.py": "test_bench_tools",
    "bench/derive/pack.py": "test_bench_tools",
    "bench/derive/run.py": "test_bench_tools",
    "bench/derive/scorecard.py": "test_bench_tools",
    "bench/derive/shim.py": "test_bench_tools",
    "memoire-design-reference/build_reference.py": "test_build_reference",
}

# --- the inventory guard ------------------------------------------------------

# This file holds the guard's own counter-examples and the positive control.
SELF = Path(__file__).resolve().relative_to(ROOT).as_posix()
NOT_CODE = (".md", ".json", ".jsonl", ".lock", ".sum", ".txt", ".svg", ".png", ".ico", ".sql", ".css", ".html")
PYTHON = re.compile(r"(?<![\w.-])python(?:3(?:\.\d+)?)?(?![\w-]|\.\w)")
ISOLATED = re.compile(r"""["']?,?\s+["']?-I(?=["'\s]|$)""")
# The only forms of the word that start no interpreter.
PROSE = re.compile(
    r"command -v python3(?=[ );]|$)"
    r"|for tool in (?:jq )?python3 "
    r"|python3 (?:is|are) required|python3 not available|python3 missing"
    r"|the claude CLI, python3 and a user$"
    r"|bash\|python3\) "            # test-lanes-test.sh, a grep pattern
    r"|\"jq\", \"python3\", \"timeout\""  # memoire-coverage.py, a PATH probe
    r"|python = bindir / \"python3\"")       # codex-parent-test.py, a fake that fails
PYTHON_PATH_VAR = re.compile(r"(\w+)=[\"']?\$\(command -v python3\)")
NODE = re.compile(r"""(?:(?<![\w./-])node|["']?\$\{?NODE\w*\}?["']?)\s+((?:-\S*\s+)*)(\S*)""")
JS_IMPORT = re.compile(r"""(?:\bfrom\s*|\bimport\s*\(?\s*|\brequire\(\s*)["']([^"'\n]+)["']""")


def tracked():
    out = subprocess.run(["git", "-C", str(ROOT), "ls-files", "-coz", "--exclude-standard"],
                         capture_output=True, check=True).stdout.decode()
    return sorted(p for p in set(out.split("\0")) if p and (ROOT / p).is_file())


def code_files():
    for name in tracked():
        if name != SELF and not name.endswith(NOT_CODE) and "/fixtures/" not in name:
            try:
                yield name, (ROOT / name).read_text(encoding="utf-8")
            except UnicodeDecodeError:
                continue


def code_lines(name, text):
    comment = ("//", "*", "/*") if name.endswith((".js", ".mjs", ".ts", ".vue", ".go")) else ("#",)
    for number, line in enumerate(text.splitlines(), 1):
        if line.lstrip().startswith(comment) and "#!" not in line:
            continue
        yield number, line


def python_calls(name, text):
    """(line number, isolated?, line) for each interpreter start in the file."""
    lines = list(code_lines(name, text))
    names = {m for _, line in lines for m in PYTHON_PATH_VAR.findall(line)}
    for number, line in lines:
        rest = PROSE.sub("", line)
        if "#!" in rest and PYTHON.search(rest):
            yield number, rest[rest.index("#!"):].rstrip() == SHEBANG, line
            continue
        for match in PYTHON.finditer(rest):
            yield number, bool(ISOLATED.match(rest, match.end())), line
        for var in names:
            for match in re.finditer(r"\$(?:%s\b|\{%s\b[^}]*\})" % (var, var), rest):
                yield number, bool(ISOLATED.match(rest, match.end())), line
        for match in re.finditer(r"sys\.executable\b", rest) if name.endswith(".py") else ():
            yield number, bool(ISOLATED.match(rest, match.end())), line


def node_faults(name, text):
    """Node resolves from its script's directory, except code it reads from
    argv, stdin or a preload, and a script named relative to the caller."""
    if name.endswith((".js", ".mjs", ".ts", ".vue", ".go", ".py")):
        return
    image = "Containerfile" in name     # WORKDIR belongs to the image
    for number, line in code_lines(name, text):
        for match in NODE.finditer(line):
            options, script = match.group(1).split(), match.group(2)
            if any(re.match(r"-$|-r|--(require|import|loader|experimental-loader)\b", o) for o in options):
                yield number, line
            elif any(o in ("-e", "-p", "--eval", "--print") for o in options):
                if any(not s.startswith("node:") for s in JS_IMPORT.findall(line)):
                    yield number, line
            elif re.search(r"\.[cm]?js\b", script) and not image and not re.match(r"[\"']?[$/]", script):
                yield number, line


def js_foreign_imports(name, text):
    package = next((p / "package.json" for p in (ROOT / name).parents if (p / "package.json").is_file()), None)
    declared = set()
    if package:
        data = json.loads(package.read_text())
        declared = {*data.get("dependencies", {}), *data.get("devDependencies", {})}
    body = "\n".join(line for _, line in code_lines(name, text))
    for spec in JS_IMPORT.findall(body):
        if not spec.startswith(("node:", "./", "../", "/")) and not any(
                spec == d or spec.startswith(d + "/") for d in declared):
            yield spec


class Inventory(unittest.TestCase):
    def test_every_python_start_is_isolated(self):
        found = 0
        for name, text in code_files():
            for number, isolated, line in python_calls(name, text):
                found += 1
                with self.subTest(at=f"{name}:{number}"):
                    self.assertTrue(isolated, f"start Python as `python3 -I` ({SHEBANG}): {line.strip()}")
        self.assertGreater(found, 100, "the enumeration came back (nearly) empty")

    def test_every_runtime_caller_has_a_case(self):
        callers = {name for name, text in code_files()
                   if not re.search(r"(^|/)tests/", name)
                   and (name.endswith(".py") or any(True for _ in python_calls(name, text)))}
        self.assertEqual(callers, set(COVERED), "COVERED and the Python callers of the checkout differ")
        for name, case in COVERED.items():
            self.assertTrue(case.startswith("static:") or hasattr(Isolation, case), f"{name}: no {case}")

    def test_python_imports_are_stdlib_or_anchored_siblings(self):
        # -I drops the script's own directory: a sibling import needs an
        # explicit absolute entry, resolved like the interpreter resolved it.
        for name, text in code_files():
            if not name.endswith(".py"):
                continue
            modules = set()
            for node in ast.walk(ast.parse(text)):
                if isinstance(node, ast.Import):
                    modules |= {a.name.split(".")[0] for a in node.names}
                elif isinstance(node, ast.ImportFrom):
                    modules.add("." if node.level else node.module.split(".")[0])
            local = modules - sys.stdlib_module_names
            with self.subTest(file=name):
                for module in local:
                    self.assertTrue(any((d / f"{module}.py").is_file() for d in list((ROOT / name).parents)[:2]),
                                    f"{module} is neither stdlib nor a sibling")
                if local:
                    self.assertIn("os.path.realpath(__file__)", text)

    def test_node_loads_nothing_from_the_caller(self):
        modules = 0
        for name, text in code_files():
            with self.subTest(file=name):
                self.assertEqual(list(node_faults(name, text)), [])
                if name.endswith((".js", ".mjs")):
                    modules += 1
                    self.assertEqual(list(js_foreign_imports(name, text)), [])
        self.assertGreater(modules, 10)

    def test_the_guard_sees_bad_lines(self):
        py = "python3"
        bad = [f"{py} - <<'PY'", f"exec {py} -c 'x'", f'{py} "$DIR/x.py"', f"/usr/bin/{py} x.py", f"{py} -u -I x.py",
               f"\t@{py} scripts/x.py", f'PY="$(command -v {py})"; "$PY" x.py', f"#!/usr/bin/env {py}",
               f"#!/usr/bin/env {py} -I", f"PY={py}", f"x | {py}", f"{py[:-1]} x.py", f"{py}.14 x.py",
               f"PYTHONPATH= {py} -m x", f"{py} -Ix"]
        good = [f"{py} -I - <<'PY'", f'"$(command -v {py})" -I x.py', f'PY="$(command -v {py})"; "$PY" -I x.py',
                SHEBANG, f"# {py} x.py", f"command -v {py} >/dev/null"]
        for line in bad:
            with self.subTest(bad=line):
                self.assertIn(False, [ok for _, ok, _ in python_calls("x.sh", line)])
        for line in good[:1] + good[2:]:
            with self.subTest(good=line):
                self.assertNotIn(False, [ok for _, ok, _ in python_calls("x.sh", line)])
        for call in (f'subprocess.run(["{py}", "x.py"])', 'subprocess.run([sys.executable, "x.py"])'):
            with self.subTest(bad=call):
                self.assertIn(False, [ok for _, ok, _ in python_calls("x.py", call)])
        self.assertEqual([ok for _, ok, _ in python_calls("x.py", f'["{py}", "-I", p]')], [True])
        nd = "node"
        for line in (f"{nd} scripts/x.mjs", f"{nd} -r ./x.js y.js", f"{nd} - <x", f"{nd} -e 'require(\"x\")'",
                     '"$NODE" x.mjs'):
            with self.subTest(bad=line):
                self.assertTrue(list(node_faults("x.sh", line)))
        for line in (f'exec {nd} "$ROOT/x.mjs"', f"{nd} -p 'process.execPath'", '"$NODE" "$BIN" --scan'):
            with self.subTest(good=line):
                self.assertFalse(list(node_faults("x.sh", line)))
        self.assertEqual(list(js_foreign_imports("scripts/x.mjs", 'import a from "evil";')), ["evil"])


# --- the runtime cases --------------------------------------------------------

def direct(path):
    """How the kernel starts this file, for one that is not executable too."""
    words = path.read_text().splitlines()[0].removeprefix("#!").split()
    if words[0].endswith("/env"):
        words = words[2:] if words[1] == "-S" else words[1:]
    return [str(path)] if os.access(path, os.X_OK) else [*words, str(path)]


def every_pythonpath(case):
    @functools.wraps(case)
    def test(self):
        for pythonpath in PYTHONPATHS:
            with self.subTest(PYTHONPATH=pythonpath):
                self.scratch(pythonpath)
                case(self)
    return test


class Isolation(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory(prefix="memoire-isolation.")
        self.addCleanup(temp.cleanup)
        self.base = Path(temp.name).resolve()
        self.count = 0

    def scratch(self, pythonpath):
        """A fresh home and a decoy working directory."""
        self.count += 1
        self.work = self.base / str(self.count)
        self.cwd = self.work / "repo"
        self.home = self.work / "home"
        self.mh = self.work / "memoire"
        for folder in (self.cwd, self.home, self.mh, self.work / "bin"):
            folder.mkdir(parents=True)
        # `python3` is this test's own interpreter: a version manager's shim
        # cannot read its config under the scratch home and warns on stderr.
        (self.work / "bin" / "python3").symlink_to(sys.executable)
        self.marker = self.work / "decoys-that-ran"
        for name in DECOYS:
            (self.cwd / f"{name}.py").write_text(
                f"open({str(self.marker)!r}, 'a').write({name + chr(10)!r})\nraise ImportError('decoy {name}')\n")
        for name in NODE_DECOYS:
            package = self.cwd / "node_modules" / name
            package.mkdir(parents=True)
            js = f"require('node:fs').appendFileSync({json.dumps(str(self.marker))}, 'node {name}\\n');\n"
            (package / "index.js").write_text(js)
            (self.cwd / f"{name}.js").write_text(js)
        self.env = {"PATH": f"{self.work / 'bin'}:{os.environ['PATH']}", "HOME": str(self.home),
                    "LANG": os.environ.get("LANG", "C.UTF-8"), "MEMOIRE_HOME": str(self.mh),
                    "XDG_CONFIG_HOME": str(self.home / ".config"), "NODE_PATH": ".",
                    "MEMOIRE_PROJECTS_REGISTRY": "/nonexistent/memoire-projects.json"}
        if pythonpath is not None:
            self.env["PYTHONPATH"] = pythonpath

    def ran(self):
        return self.marker.read_text().split("\n")[:-1] if self.marker.exists() else []

    def run_in_decoys(self, argv, rc=0, **options):
        result = subprocess.run([str(a) for a in argv], cwd=self.cwd, env=self.env, text=True,
                                capture_output=True, timeout=30, **options)
        self.assertEqual(self.ran(), [], "a module of the working directory ran")
        self.assertEqual(result.returncode, rc, result.stderr)
        return result

    def tool(self, name, body):
        path = self.work / "bin" / name
        path.write_text("#!/usr/bin/env bash\n" + body)
        path.chmod(0o755)
        return path

    def test_the_decoys_are_live(self):
        """Positive control: without -I each exposure does load a decoy.

        Only a module that is a .py file can stand here. An extension module
        such as fcntl is a shared library on one host and compiled into the
        interpreter on another, where no directory is searched for it; os and
        site are frozen everywhere. The first check refuses all of them on any
        host, so the control cannot pass here and fail on the next one.
        """
        controls = ("secrets", "json")
        origins = subprocess.run(
            ["python3", "-I", "-c", "import importlib.util as u, sys\n"
             "for name in sys.argv[1:]: print(u.find_spec(name).origin)", *controls],
            text=True, capture_output=True, timeout=30, check=True).stdout.splitlines()
        for name, origin in zip(controls, origins, strict=True):
            self.assertRegex(origin, r"\.py\Z", f"{name} is no .py file: a decoy does not shadow it on every host")
        for pythonpath, argv, expected in (
                (None, ["python3", "-c", f"import {controls[0]}"], controls[0]),
                (None, ["python3", "-"], controls[1]),
                (".", ["python3", str(BENCH / "shim.py"), "--help"], "sitecustomize"),
                (":/nonexistent", ["python3", str(BENCH / "shim.py"), "--help"], "sitecustomize")):
            with self.subTest(PYTHONPATH=pythonpath, argv=argv):
                self.scratch(pythonpath)
                subprocess.run(argv, cwd=self.cwd, env=self.env, input=f"import {controls[1]}\n", text=True,
                               capture_output=True, timeout=30)
                self.assertIn(expected, self.ran())

    @every_pythonpath
    def test_token_rotate(self):
        token = self.mh / "token"
        token.write_text("old\n")
        result = self.run_in_decoys([SCRIPTS / "token-rotate.sh"])
        self.assertRegex(token.read_text(), r"\A[A-Za-z0-9_-]{43}\n\Z")
        self.assertEqual(stat.S_IMODE(token.stat().st_mode), 0o600)
        self.assertEqual([p.read_text() for p in self.mh.glob("token.*.bak")], ["old\n"])
        self.assertEqual(result.stdout.splitlines()[0], f"rotated {token}")
        self.assertEqual(result.stderr, "")
        # A relative target stays relative to the caller.
        self.env["MEMOIRE_TOKEN_FILE"] = "relative-token"
        self.run_in_decoys([SCRIPTS / "token-rotate.sh"])
        self.assertRegex((self.cwd / "relative-token").read_text(), r"\A[A-Za-z0-9_-]{43}\n\Z")

    @every_pythonpath
    def test_acpx_tick_and_adapter(self):
        sessions = self.work / "sessions"
        sessions.mkdir()
        made = subprocess.run(["python3", "-I", str(ROOT / "tests/foreign/acpx-journal-fixtures.py"), "basic",
                               str(sessions), "agent=/home/u/.agents/bin/antigravity-acp.py"],
                              capture_output=True, text=True, timeout=30)
        self.assertEqual(made.returncode, 0, made.stderr)
        (self.home / ".config/memoire").mkdir(parents=True)
        (self.home / ".config/memoire/acpx-exclude").touch()
        queue = self.tool("queue", 'while (( $# )); do [[ "$1" == *-batch-file ]] && cat "$2" >> "$QUEUED"; shift; done\n')
        queued = self.work / "queued.jsonl"
        self.env.update(MEMOIRE_CAPTURE_ACPX="on", MEMOIRE_ACPX_SESSIONS_DIR=str(sessions),
                        MEMOIRE_ACPX_ARCHIVE_DIR=str(self.work / "none"), MEMOIRE_ACPX_TICK_QUIET_S="0",
                        MEMOIRE_TICK_SINCE_S="999999999", MEMOIRE_QUEUE_BIN=str(queue), QUEUED=str(queued),
                        MEMOIRE_ACPX_REGISTRY="/nonexistent", MEMOIRE_HARNESS_INVENTORY="/nonexistent")
        result = self.run_in_decoys([SCRIPTS / "memoire-capture-acpx-tick.sh"])
        self.assertEqual((result.stdout, result.stderr), ("", ""))
        log = (self.mh / "log/capture-acpx-tick.log").read_text()
        self.assertRegex(log, r"tick_acpx records=1 skipped=0 failed_records=0 failed_events=0 summary=1 .*rc=0\n\Z")
        self.assertGreater(len([json.loads(line) for line in queued.read_text().splitlines()]), 1)

    @every_pythonpath
    def test_codex_subagent_context(self):
        parent, child = ("%s-1111-4111-8111-111111111111" % (c * 8) for c in "12")
        sessions = self.home / ".codex/sessions/2026/10/29"
        sessions.mkdir(parents=True)

        def rollout(thread, source, *lines):
            path = sessions / f"rollout-2026-10-29T10-00-00-{thread}.jsonl"
            meta = {"type": "session_meta", "payload": {"id": thread, "cwd": str(self.cwd), "source": source}}
            path.write_text("".join(json.dumps(line) + "\n" for line in (meta, *lines)))
            return path
        parent_path = rollout(
            parent, "cli",
            {"type": "event_msg", "payload": {"type": "task_started", "turn_id": "t"}},
            {"type": "response_item", "timestamp": "2026-10-29T10:00:03Z",
             "payload": {"type": "message", "role": "assistant",
                         "content": [{"type": "output_text", "text": "PARENT-CANARY"}]}},
            {"type": "response_item", "timestamp": "2026-10-29T10:00:04Z",
             "payload": {"type": "function_call", "name": "spawn_agent", "call_id": "s", "arguments": "{}"}})
        child_path = rollout(child, {"subagent": {"thread_spawn": {"parent_thread_id": parent}}})
        (self.mh / "capture-tick.env").write_text("MEMOIRE_SUBAGENT_CONTEXT=on\n")
        request = {"session_id": parent, "agent_id": child, "agent_type": "worker", "cwd": str(self.cwd),
                   "transcript_path": str(child_path), "hook_event_name": "SubagentStart"}
        result = self.run_in_decoys([SCRIPTS / "memoire-subagent-context-codex.sh"], input=json.dumps(request))
        self.assertIn("PARENT-CANARY", result.stdout)
        self.assertIn(f"Parent session {parent}", result.stdout)
        self.assertEqual(result.stderr, "")
        # The resolver by itself, its rollout named relative to the caller.
        result = self.run_in_decoys([*direct(SCRIPTS / "memoire-codex-parent.py"),
                                     os.path.relpath(child_path, self.cwd), child])
        self.assertEqual(json.loads(result.stdout)["path"], str(parent_path))

    @every_pythonpath
    def test_coverage(self):
        inventory = self.cwd / "harnesses.json"
        inventory.write_text(json.dumps({"schema": "liaison-harness-registry/1", "harnesses": {
            "none": {"status": "active", "acpx_agents": []}, "bare": {"status": "active", "acpx_agents": []}}}))
        (self.cwd / "lanes.json").write_text(json.dumps({"schema": "memoire-capture-lanes/1", "acpx_lane": {},
            "harnesses": {"none": {"native": {"lane": "none", "applicable": False, "reason": "it has no native session"}}}}))
        self.env.update(MEMOIRE_HARNESS_INVENTORY="harnesses.json", MEMOIRE_CAPTURE_LANES="lanes.json",
                        MEMOIRE_ACPX_REGISTRY="absent.json", MEMOIRE_COVERAGE_OUT="out/memoire.json",
                        MEMOIRE_SYSTEMCTL="false")
        result = self.run_in_decoys([*direct(SCRIPTS / "memoire-coverage.py"), "--print", "--publish"])
        self.assertIn("no capture lane declared", result.stdout)
        table = json.loads((self.cwd / "out/memoire.json").read_text())["surfaces"]["memoire.capture"]
        self.assertEqual({h: r["native"]["disposition"] for h, r in table.items()}, {"none": "n/a", "bare": "gap"})
        self.run_in_decoys([*direct(SCRIPTS / "memoire-coverage.py"), "--strict"], rc=1)

    @every_pythonpath
    def test_attribute_claude(self):
        # The unit without a manager: named values in, the command as given.
        self.tool("systemd-run", 'while [[ "$1" != -- ]]; do [[ "$1" == --setenv=* ]] && export "${1#--setenv=}"; shift; done\n'
                                 'shift; exec "$@"\n')
        self.tool("claude", "exit 9\n")
        (self.work / "run").mkdir()
        self.env["XDG_RUNTIME_DIR"] = str(self.work / "run")
        transcript = self.work / "transcript.jsonl"
        transcript.write_text(json.dumps({"type": "user", "uuid": "u1",
                                          "message": {"role": "user", "content": "hello"}}) + "\n")

        def payload(session):
            return json.dumps({"session_id": session, "transcript_path": str(transcript), "cwd": str(self.cwd)})
        result = self.run_in_decoys([SCRIPTS / "memoire-attribute-claude.sh"], input=payload("hook"))
        self.assertEqual((result.stdout, result.stderr), ("", ""))
        (self.cwd / "payload.json").write_text(payload("direct"))
        self.run_in_decoys([*direct(SCRIPTS / "memoire-attribute-claude.py"), "payload.json"])
        self.assertFalse((self.cwd / "payload.json").exists())
        for session in ("hook", "direct"):
            self.assertIn("no memoire call", (self.mh / f"hooks/attrib/{session}.jsonl").read_text())
        self.assertEqual(list((self.work / "run/memoire-attrib").iterdir()), [])

    @every_pythonpath
    def test_bench_tools(self):
        self.run_in_decoys(direct(BENCH / "benchlib.py"))
        for name in ("freeze", "incumbent", "pack", "run", "scorecard", "shim"):
            result = self.run_in_decoys([*direct(BENCH / f"{name}.py"), "--help"])
            self.assertIn(f"usage: {name}.py", result.stdout)
        # Through a symlink, siblings are still those of the real file.
        link = self.work / "bin" / "freeze"
        link.symlink_to(BENCH / "freeze.py")
        self.run_in_decoys([link, "--help"])

    @every_pythonpath
    def test_build_reference(self):
        source = ROOT / "memoire-design-reference"
        copy = self.work / "reference"
        shutil.copytree(source, copy)
        (copy / "REFERENCE-COMPLETE.md").unlink()
        self.run_in_decoys(direct(copy / "build_reference.py"))
        self.assertEqual((copy / "REFERENCE-COMPLETE.md").read_bytes(),
                         (source / "REFERENCE-COMPLETE.md").read_bytes())

    @every_pythonpath
    def test_node_entry_points(self):
        # Resolved with the caller's environment: a version-manager shim needs it.
        probe = shutil.which("node") and subprocess.run(["node", "-p", "process.execPath"], capture_output=True, text=True)
        if not probe or probe.returncode:
            print("SKIP: node not available", flush=True)
            self.skipTest("node not available")
        node = probe.stdout.strip()
        self.env.update(MEMOIRE_NODE=node, MEMOIRE_CAPTURE_PI="on")
        self.run_in_decoys([SCRIPTS / "memoire-capture-pi-tick.sh"])
        log = next(self.mh.rglob("*tick*.log")).read_text()
        self.assertRegex(log, r"tick_pi sessions=0 .* rc=0")
        loader = self.work / "load.mjs"
        loader.write_text("for (const p of process.argv.slice(2)) console.log(Object.keys(await import(p)).length > 0);\n")
        result = self.run_in_decoys([node, loader, SCRIPTS / "opencode-plugin/memoire.js",
                                     SCRIPTS / "pi-extension/memoire.js"])
        self.assertEqual(result.stdout, "true\ntrue\n")


if __name__ == "__main__":
    program = unittest.main(exit=False)
    if not program.result.wasSuccessful():
        sys.exit(1)
    print("cwd-import-isolation-test: OK")
