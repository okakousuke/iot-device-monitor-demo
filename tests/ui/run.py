"""ビルド済みの製品と実際のChromeで画面を検査する入口（標準ライブラリのみ）。

ログには固定の検査ID、段階、集計だけを出す。閲覧者の初期パスワードは
メモリと、Nodeの標準入力パイプだけで扱う。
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

ROOT = Path(__file__).resolve().parents[2]
BROWSER_SCRIPT = Path(__file__).resolve().with_name("browser.cjs")
WINDOWS = os.name == "nt"
BINARY = ROOT / ("iot-monitor.exe" if WINDOWS else "iot-monitor")

# 各待ち時間の上限（秒）。すべて使い切っても合計58秒未満に収める。
READY_SECONDS = 8
BROWSER_SECONDS = 33  # browser.cjs 自身の期限（30秒）より長くする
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

STAGES = ["input", "launch", "login", "live", "logout", "close"]
STAGES += [f"{part} {width}" for width in WIDTHS for part in ("overview", "list", "history")]

# Nodeの出力のうち、ここにある行だけをログへ出す。
SAFE_LINES = {f"{result} {name}" for result in ("PASS", "FAIL") for name in CHECKS}
SAFE_LINES |= {f"STAGE {stage}" for stage in STAGES}


class Failure(Exception):
    """そのままログへ出せる、固定の英数字の理由だけを持つ失敗。"""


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


def run_browser(viewer: dict[str, str], temp: Path) -> None:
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
            output, _ = proc.communicate(json.dumps(viewer).encode("ascii"), timeout=BROWSER_SECONDS)
        except subprocess.TimeoutExpired:
            timed_out = True
            proc.kill()
            output, _ = proc.communicate(timeout=KILL_SECONDS)
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait(timeout=KILL_SECONDS)

    lines = output.decode("ascii", "replace").splitlines()
    for line in lines:
        if line in SAFE_LINES:
            say(line)
    passed = {line for line in lines if line in SAFE_LINES and line.startswith("PASS ")}
    say(f"CHECKS {len(passed)}/{len(CHECKS)}")
    if timed_out:
        raise Failure("browser timeout")
    if proc.returncode != 0:
        raise Failure("browser checks failed")
    if lines != [f"PASS {name}" for name in CHECKS]:
        raise Failure("browser results do not match expected checks")


def run_suite(temp: Path, started: list) -> None:
    if not BINARY.is_file():
        raise Failure("binary not found")
    data, browser_temp = temp / "data", temp / "browser"
    data.mkdir()
    browser_temp.mkdir()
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
        run_browser(viewer, browser_temp)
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
