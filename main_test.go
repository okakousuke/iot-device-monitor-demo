package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// SSEを接続したままでもすぐに終了し、保存した内容で再起動できることを確認する。
func TestRunShutdownAndRestart(t *testing.T) {
	port, dir := freePort(t), t.TempDir()
	url := fmt.Sprintf("http://127.0.0.1:%d", port)
	testAuth(t, dir, time.Now)
	state := func() (v Snapshot, err error) {
		req, _ := http.NewRequest("GET", url+"/api/state", nil)
		req.Header.Set("Cookie", cookie(url, adminToken))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return v, err
		}
		defer res.Body.Close()
		return v, json.NewDecoder(res.Body).Decode(&v)
	}
	start := func(sim bool) (stop func()) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- run(ctx, port, dir, t.TempDir(), sim) }()
		waitFor(t, "起動", func() bool { _, err := state(); return err == nil })
		return func() {
			t.Helper()
			begin := time.Now()
			cancel()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if d := time.Since(begin); d > 3*time.Second {
				t.Errorf("終了に %v かかった", d)
			}
		}
	}

	stop := start(true)
	waitFor(t, "シミュレーターの受信", func() bool {
		v, err := state()
		return err == nil && len(v.Events) == 6
	})
	s := openStream(t, url)
	s.next(t)
	// 二重起動はポートの確保に失敗し、データには触れない
	other := filepath.Join(dir, "other")
	if err := run(t.Context(), port, other, t.TempDir(), false); err == nil {
		t.Error("二重起動できてしまった")
	}
	if _, err := os.Stat(other); !os.IsNotExist(err) {
		t.Errorf("二重起動でデータフォルダが作られた: %v", err)
	}
	stop()

	stop = start(false)
	v, err := state()
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range v.Devices {
		if d.LastSeen == 0 || len(d.History) == 0 {
			t.Errorf("%s が復元されていない: %+v", d.ID, d)
		}
	}
	stop()
}

// TestHelperServer は、別プロセスのサーバーとして他のテストから起動される。
func TestHelperServer(t *testing.T) {
	dir := os.Getenv("IOT_MONITOR_TEST_DATA")
	if dir == "" {
		t.Skip("他のテストから起動する補助用")
	}
	port, err := strconv.Atoi(os.Getenv("IOT_MONITOR_TEST_PORT"))
	if err != nil {
		t.Fatal(err)
	}
	if err := run(context.Background(), port, dir, dir, false); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(3)
	}
}

type process struct {
	cmd  *exec.Cmd
	url  string
	log  strings.Builder
	done chan struct{}
}

func startProcess(t *testing.T, dir string) *process {
	t.Helper()
	port := freePort(t)
	p := &process{cmd: exec.Command(os.Args[0], "-test.run=^TestHelperServer$"), done: make(chan struct{})}
	p.url = fmt.Sprintf("http://127.0.0.1:%d", port)
	p.cmd.Env = append(os.Environ(), "IOT_MONITOR_TEST_DATA="+dir, fmt.Sprintf("IOT_MONITOR_TEST_PORT=%d", port))
	p.cmd.Stderr = &p.log
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { p.cmd.Wait(); close(p.done) }()
	t.Cleanup(p.kill)
	return p
}

func (p *process) kill() {
	p.cmd.Process.Kill()
	<-p.done
}

func (p *process) waitReady(t *testing.T) {
	t.Helper()
	waitFor(t, "別プロセスの起動", func() bool {
		res, err := http.Get(p.url + "/api/session")
		if err != nil {
			return false
		}
		res.Body.Close()
		return res.StatusCode == http.StatusOK
	})
}

// 別ポートの二重起動でD-01の受信が消えた不具合の回帰テスト。
// 実際に別プロセスを起動し、拒否・強制終了・再起動の後もデータが残ることを確認する。
func TestSecondProcessIsRejectedAndDataSurvivesKill(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testAuth(t, dir, time.Now)
	reading := func(p *process, id string) {
		t.Helper()
		body := fmt.Sprintf(`{"deviceId":%q,"temperature":41}`, id)
		if got, msg := send(t, "POST", p.url+"/api/readings", "application/json", body); got != 204 {
			t.Fatalf("%s: status = %d %s", id, got, msg)
		}
	}
	first := startProcess(t, dir)
	first.waitReady(t)
	reading(first, "D-01")

	second := startProcess(t, dir)
	select {
	case <-second.done:
	case <-time.After(10 * time.Second):
		t.Fatal("二重起動が拒否されない")
	}
	if code := second.cmd.ProcessState.ExitCode(); code != 3 || !strings.Contains(second.log.String(), "別のサーバーが使用しています") {
		t.Fatalf("exit = %d, log = %s", code, second.log.String())
	}

	reading(first, "D-02") // 拒否の後も、先に起動したサーバーは動作を続ける
	for range 3 {
		first.kill()
		first = startProcess(t, dir) // 強制終了の直後でも起動できる
		first.waitReady(t)
	}
	first.kill()

	h := startAt(t, dir, wallClock())
	for _, id := range []string{"D-01", "D-02"} {
		if d := h.p.find(id); len(d.History) != 1 || d.State != StateNormal {
			t.Errorf("%s のデータが失われた: %+v", id, d)
		}
	}
}
