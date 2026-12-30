"""ビルド済みの製品と実際のChromeで画面を検査する入口（標準ライブラリのみ）。

ログには固定の検査ID、段階、原因の分類、検証済みの数値、集計だけを出す。
閲覧者の初期パスワードは、メモリとNodeの標準入力パイプだけで扱う。
"""

from __future__ import annotations

import json
import os
import re
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time
from pathlib import Path
from typing import NamedTuple

ROOT = Path(__file__).resolve().parents[2]
BROWSER_SCRIPT = Path(__file__).resolve().with_name("browser.cjs")
WINDOWS = os.name == "nt"
BINARY = ROOT / ("iot-monitor.exe" if WINDOWS else "iot-monitor")

# 各待ち時間の上限（秒）。製品の起動からNodeの終了までは、合わせて42秒の共有期限で抑える。
# 強制終了の待ちを含む合計は58秒（42+2+2+7+2+1+2）で、外側の60秒の監視に対して余裕を残す。
# 待ち時間の合計であり、全体の実行時間を保証するものではない。
READY_SECONDS = 8
BROWSER_SECONDS = 38  # browser.cjs 自身の期限（起動を含めて35秒）より長くする
SHARED_SECONDS = 42  # 製品の起動直前から数える、起動待ちとNodeの共有期限
STOP_SECONDS = 7  # 製品側の停止処理の上限（5秒）より長くする
KILL_SECONDS = 2
READER_SECONDS = 1
REMOVE_SECONDS = 2

PASSWORD_LINE = re.compile(r"初期パスワード（この1回だけ表示します） viewer: (\S+)")
ORIGIN_LINE = re.compile(
    r"\d{4}/\d\d/\d\d \d\d:\d\d:\d\d 起動しました: (http://127\.0\.0\.1:([1-9]\d{0,4}))",
    re.ASCII,
)

# browser.cjs とは別に期待値を持ち、欠落・重複・順序違いも不合格にする。
WIDTHS = (1280, 390)
CHECKS = [
    "login page",
    "viewer",
    "six live cards",
    "SSE and 6 histories advancing",
]
for _width in WIDTHS:
    _names = ["viewport", "tiles", "names", "states", "readings", "graphs"]
    _names += [f"list {number}" for number in range(1, 7)]
    _names += ["six events", "filter", "restore"]
    _names += ["scroll"] if _width == 390 else []
    _names += ["live"]
    CHECKS += [f"{_width} {name}" for name in _names]
CHECKS += ["signed out", "no external page requests or errors"]

# 段階の順番と、それぞれで合格するはずの検査の数。
STAGES = [("input", 0), ("launch", 0), ("context", 0), ("route", 0), ("page", 0)]
STAGES += [("open", 1), ("login", 1), ("live", 2)]
for _width in WIDTHS:
    STAGES += [(f"overview {_width}", 6), (f"list {_width}", 6)]
    STAGES += [(f"history {_width}", 5 if _width == 390 else 4)]
STAGES += [("logout", 2), ("close", 0)]


def build_plan() -> list[tuple[str, str]]:
    """最後まで成功したときの出力を、行の種類と名前の順番で表す。"""
    names = iter(CHECKS)
    plan = [("VERSION", "playwright")]
    for stage, count in STAGES:
        plan.append(("START", stage))
        plan += [("PASS", next(names)) for _ in range(count)]
        plan.append(("DONE", stage))
        if stage == "launch":
            plan.append(("VERSION", "chrome"))
    return plan


PLAN = build_plan()
MILLISECONDS = r"(0|[1-9]\d{0,4})ms"
TAILS = {
    "VERSION": r" (?:unknown|\d{1,5}(?:\.\d{1,5}){1,3})",
    "START": f" at {MILLISECONDS}",
    "DONE": f" in {MILLISECONDS}",
    "PASS": "",
}
STOPPED_LINE = re.compile(
    rf"STOPPED ([a-z]+(?: \d+)?) by (timeout|deadline|launch-error|disconnected|check|error) after {MILLISECONDS}",
    re.ASCII,
)


class Failure(Exception):
    """そのままログへ出せる、固定の英数字の理由だけを持つ失敗。"""


class Report(NamedTuple):
    lines: list[str]  # 検証を通り、ログへ出してよい行
    valid: bool  # 未知の行、順番違い、不正な数値、途中で切れた行がない
    stopped: str | None  # browser.cjs が報告した中断の分類


def say(line: str) -> None:
    print(line, flush=True)


def watch(stream, found: dict[str, str], ready: threading.Event) -> None:
    """必要な2行だけを取り出し、残りは終了まで読み捨てる。"""
    try:
        for raw in stream:
            if ready.is_set():
                continue
            line = raw.decode("utf-8", "replace").rstrip("\r\n")
            if match := PASSWORD_LINE.fullmatch(line):
                found["password"] = match[1]
            elif (match := ORIGIN_LINE.fullmatch(line)) and int(match[2]) <= 65535:
                found["origin"] = match[1]
            if len(found) == 2:
                ready.set()
    finally:
        ready.set()  # 起動前に終了した場合も、待つ側をすぐに起こす


def browser_environment(temp: Path) -> dict[str, str]:
    """入力値を記録し得るデバッグ設定を外し、一時ファイルの場所を限定する。"""
    removed = ("DEBUG", "NODE_", "PWDEBUG", "PW_", "PLAYWRIGHT")
    env = {k: v for k, v in os.environ.items() if not k.upper().startswith(removed)}
    env.update(dict.fromkeys(("TMPDIR", "TEMP", "TMP"), str(temp)))
    return env


def parse_report(output: bytes) -> Report:
    """Nodeの出力を予定の順番と照合し、最初の不正な行から先を採用しない。"""
    *lines, rest = output.decode("ascii", "replace").split("\n")
    accepted: list[str] = []
    stopped = None
    check_failed = False
    stage = ""
    position = started = clock = 0
    for line in lines:
        kind, name = PLAN[position] if position < len(PLAN) else ("", "")
        at = clock
        if stopped:
            break
        if match := STOPPED_LINE.fullmatch(line):
            at = started + int(match[3])
            if match[1] != stage or (match[2] == "check") != check_failed:
                break
            stopped = match[2]
        elif check_failed:
            break
        elif kind == "PASS" and line == f"FAIL {name}":
            check_failed = True
        elif kind and (match := re.fullmatch(re.escape(f"{kind} {name}") + TAILS[kind], line, re.ASCII)):
            position += 1
            if kind == "START":
                stage, at = name, int(match[1])
                started = at
            elif kind == "DONE":
                at = started + int(match[1])
        else:
            break
        if not clock <= at <= BROWSER_SECONDS * 1000:
            stopped = None
            break
        clock = at
        accepted.append(line)
    return Report(accepted, not rest and len(accepted) == len(lines), stopped)


def find_problem(report: Report, returncode: int, timed_out: bool) -> str | None:
    """失敗の理由を固定の文で返す。すべて期待どおりのときだけNoneを返す。"""
    if timed_out:
        return "browser timeout"
    if not report.valid:
        return "browser output is invalid"
    if report.stopped and returncode == 0:
        return "browser exit code does not match its output"
    if report.stopped == "check":
        return "browser checks failed"
    if report.stopped:
        return f"browser stopped by {report.stopped}"
    if returncode != 0:
        return "browser process exited abnormally" if report.lines else "browser process exited without diagnostics"
    passed = [line for line in report.lines if line.startswith("PASS ")]
    if passed != [f"PASS {name}" for name in CHECKS] or len(report.lines) != len(PLAN):
        return "browser results do not match expected checks"
    return None


def run_browser(viewer: dict[str, str], temp: Path, deadline: float) -> None:
    node = shutil.which("node")
    if node is None:
        raise Failure("node not found")
    proc = subprocess.Popen(
        [node, str(BROWSER_SCRIPT)],
        cwd=ROOT,
        env=browser_environment(temp),
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        stderr=subprocess.DEVNULL,
    )
    timed_out = False
    try:
        try:
            remaining = max(0, min(BROWSER_SECONDS, deadline - time.monotonic()))
            output, _ = proc.communicate(json.dumps(viewer).encode("ascii"), timeout=remaining)
            timed_out = time.monotonic() >= deadline  # 期限後に終わった場合も合格にしない
        except subprocess.TimeoutExpired:
            timed_out = True
            proc.kill()
            output, _ = proc.communicate(timeout=KILL_SECONDS)
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait(timeout=KILL_SECONDS)

    report = parse_report(output)
    for line in report.lines:
        say(line)
    passed = sum(line.startswith("PASS ") for line in report.lines)
    say(f"CHECKS {passed}/{len(CHECKS)}")
    if problem := find_problem(report, proc.returncode, timed_out):
        raise Failure(problem)


def run_suite(temp: Path, started: list) -> None:
    if not BINARY.is_file():
        raise Failure("binary not found")
    data, browser_temp = temp / "data", temp / "browser"
    data.mkdir()
    browser_temp.mkdir()
    deadline = time.monotonic() + SHARED_SECONDS
    app = subprocess.Popen(
        [str(BINARY), "-port", "0", "-data", str(data)],
        cwd=ROOT,
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.PIPE,
        creationflags=subprocess.CREATE_NEW_PROCESS_GROUP if WINDOWS else 0,
    )
    viewer: dict[str, str] = {}
    ready = threading.Event()
    reader = threading.Thread(target=watch, args=(app.stderr, viewer, ready), daemon=True)
    started.append((app, reader))  # 以後の失敗でも必ず停止できるよう、先に登録する
    reader.start()
    if not ready.wait(READY_SECONDS):
        raise Failure("app startup timeout")
    if len(viewer) != 2:
        raise Failure("app startup failed")
    try:
        run_browser(viewer, browser_temp, deadline)
    finally:
        viewer.clear()


def stop_app(app: subprocess.Popen, reader: threading.Thread) -> None:
    """自分が起動した製品だけを通常の手順で止め、終了コード0を求める。"""
    try:
        if app.poll() is not None:
            raise Failure("app exited early")
        app.send_signal(signal.CTRL_BREAK_EVENT if WINDOWS else signal.SIGTERM)
        try:
            code = app.wait(timeout=STOP_SECONDS)
        except subprocess.TimeoutExpired:
            raise Failure("app shutdown timeout") from None
        if code != 0:
            raise Failure("app exit code is not zero")
    finally:
        if app.poll() is None:
            app.kill()
            app.wait(timeout=KILL_SECONDS)
        reader.join(READER_SECONDS)
        if not reader.is_alive():
            app.stderr.close()


def remove_temp(temp: Path) -> None:
    """Windowsで終了直後のファイルが解放されるまで、短い間だけ待って消す。"""
    deadline = time.monotonic() + REMOVE_SECONDS
    while True:
        try:
            shutil.rmtree(temp)
            return
        except OSError:
            if time.monotonic() >= deadline:
                raise Failure("temporary directory cleanup failed") from None
            time.sleep(0.1)


def attempt(errors: list[str], label: str, action, *args) -> None:
    """失敗を固定の理由へ置き換え、続く後始末を必ず実行できるようにする。"""
    try:
        action(*args)
    except Failure as error:
        errors.append(str(error))
    except (Exception, KeyboardInterrupt, SystemExit):
        errors.append(f"{label} interrupted or failed unexpectedly")


def main() -> int:
    # 中断の要求を受けたときも後始末へ進む。
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(1))
    errors: list[str] = []
    started: list = []
    temp = Path(tempfile.mkdtemp(prefix="iot-ui-"))
    attempt(errors, "suite", run_suite, temp, started)
    for app, reader in started:
        attempt(errors, "app shutdown", stop_app, app, reader)
    attempt(errors, "cleanup", remove_temp, temp)
    for error in errors:
        say(f"ERROR {error}")
    say("RESULT failed" if errors else "RESULT ok")
    return 1 if errors else 0


if __name__ == "__main__":
    sys.exit(main())
