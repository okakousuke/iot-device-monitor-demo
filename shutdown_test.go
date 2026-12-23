package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

// startRun は run を起動し、応答できる状態になってから、停止にかかった時間を返す関数を返す。
func startRun(t *testing.T, dir string, sim bool) (addr string, stop func() time.Duration) {
	t.Helper()
	testAuth(t, dir, time.Now)
	port := freePort(t)
	addr = fmt.Sprintf("127.0.0.1:%d", port)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, port, dir, t.TempDir(), sim) }()
	t.Cleanup(cancel)
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	waitFor(t, "起動", func() bool {
		res, err := client.Get("http://" + addr + "/")
		if err == nil {
			res.Body.Close()
		}
		return err == nil
	})
	return addr, func() time.Duration {
		t.Helper()
		begin := time.Now()
		cancel()
		if err := <-done; err != nil {
			t.Errorf("停止時のエラー: %v", err)
		}
		return time.Since(begin)
	}
}

// 停止時に接続が残っていると、5秒待って期限切れになることがあった不具合の回帰テスト。
func TestShutdownDoesNotWaitForStalledConnections(t *testing.T) {
	const head = " HTTP/1.1\r\nHost: localhost\r\n"
	admin := "Cookie: " + cookie("http://localhost", adminToken) + "\r\n"
	dial := func(t *testing.T, addr, data string) net.Conn {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		if _, err := io.WriteString(c, data); err != nil {
			t.Fatal(err)
		}
		return c
	}
	for name, connect := range map[string]func(t *testing.T, addr string){
		"接続なし":       func(*testing.T, string) {},
		"接続しただけ":     func(t *testing.T, a string) { dial(t, a, "") },
		"ヘッダーの送信が途中": func(t *testing.T, a string) { dial(t, a, "GET /"+head) },
		"本文の送信が途中": func(t *testing.T, a string) {
			dial(t, a, "POST /api/readings"+head+admin+"Content-Type: application/json\r\nContent-Length: 50\r\n\r\n{")
		},
		"応答後に維持した接続": func(t *testing.T, a string) {
			if _, err := dial(t, a, "GET /"+head+"\r\n").Read(make([]byte, 1)); err != nil {
				t.Fatal(err)
			}
		},
		"受信中のSSE": func(t *testing.T, a string) {
			for range 10 {
				openStream(t, "http://"+a).next(t)
			}
		},
		"読み取らないSSE": func(t *testing.T, a string) {
			c := dial(t, a, "")
			c.(*net.TCPConn).SetReadBuffer(1024)
			io.WriteString(c, "GET /api/events"+head+admin+"\r\n")
			for i := range 4_000 { // 送信バッファーが埋まり、サーバーの書き込みが止まるまで変更を続ける
				body := fmt.Sprintf(`{"deviceId":"D-0%d","temperature":4%d}`, i%6+1, i%10)
				if got, msg := send(t, "POST", "http://"+a+"/api/readings", "application/json", body); got != 204 {
					t.Fatal(got, msg)
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			addr, stop := startRun(t, t.TempDir(), false)
			connect(t, addr)
			time.Sleep(100 * time.Millisecond) // サーバーが接続を受け付けるのを待つ
			if d := stop(); d > 2*time.Second {
				t.Errorf("停止に %v かかった", d)
			}
		})
	}
}

// シミュレーターとSSEが動いたまま停止と再起動を繰り返しても、すぐに止まり、履歴が失われない。
func TestRepeatedShutdownAndRestart(t *testing.T) {
	dir := t.TempDir()
	var events int64
	for i := range 8 {
		addr, stop := startRun(t, dir, true)
		v := openStream(t, "http://"+addr).next(t)
		if len(v.Events) > 0 {
			if v.Events[0].ID < events {
				t.Fatalf("%d回目: 履歴が %d から %d に減った", i, events, v.Events[0].ID)
			}
			events = v.Events[0].ID
		}
		if d := stop(); d > 2*time.Second {
			t.Errorf("%d回目: 停止に %v かかった", i, d)
		}
	}
	if events == 0 {
		t.Error("シミュレーターの受信が記録されていない")
	}
}
