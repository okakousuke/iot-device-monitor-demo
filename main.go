// iot-device-monitor-demo は、架空のIoT機器を監視するローカル専用のデモ。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if len(os.Args) > 1 && os.Args[1] == "client" {
		if err := clientMain(ctx, os.Args[2:], os.Getenv(keyVariable)); err != nil && !errors.Is(err, flag.ErrHelp) {
			log.Fatal(err)
		}
		return
	}
	port := flag.Int("port", 8787, "待ち受けポート（127.0.0.1 のみ）")
	dataDir := flag.String("data", "data", "データの保存先フォルダ（変更する場合はGitリポジトリの外を推奨）")
	publicDir := flag.String("public", "public", "画面ファイルのフォルダ")
	sim := flag.Bool("simulate", true, "架空機器のシミュレーターを動かす")
	end := flag.Bool("end-sessions", false, "全利用者のログインを終えてから始める（控えから戻したとき用）")
	flag.Parse()
	if err := run(ctx, *port, *dataDir, *publicDir, *sim, *end); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, port int, dataDir, publicDir string, sim, endSessions bool) error {
	if _, err := os.Stat(filepath.Join(publicDir, "app.js")); err != nil {
		log.Print("画面が未ビルドです。先に npm run build を実行してください")
	}
	if !validTime(wallClock()) {
		return errors.New("PCの日時が正しくないため起動できません")
	}
	// 同じポートの二重起動はここで、同じ保存先の二重起動は openData のロックで拒否する。
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return err
	}
	defer ln.Close()
	store, state, auth, issued, err := openData(dataDir, time.Now)
	if err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(issued)) {
		fmt.Fprintf(os.Stderr, "初期パスワード（この1回だけ表示します） %s: %s\n", name, issued[name])
	}
	if endSessions {
		if err := auth.EndSessions(); err != nil {
			return errors.Join(err, store.Close())
		}
		log.Print("全利用者のログインを終えました")
	}
	m := newMonitor(state, store, wallClock)

	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var unused unusedConns
	srv := &http.Server{
		ConnState:         unused.track,
		Handler:           newHandler(m, auth, publicDir),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		IdleTimeout:       60 * time.Second,
		// 停止時にSSEと受信途中の要求も終えられるよう、全リクエストに ctx を引き継ぐ。
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()

	url := "http://" + ln.Addr().String()
	log.Printf("起動しました: %s", url)
	var background sync.WaitGroup // 保存先を閉じる前に、すべての終了を待つ
	if sim {
		background.Go(func() { simulate(ctx, m, auth, url) })
	}
	background.Go(func() {
		t := time.NewTicker(500 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				m.Tick()
				auth.Flush()
			}
		}
	})

	select {
	case err = <-served:
		stop()
	case <-ctx.Done():
		log.Print("終了します")
		unused.close()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err = srv.Shutdown(sctx); err != nil {
			err = errors.Join(fmt.Errorf("処理中の接続が終わらないため、強制的に閉じました: %w", err), srv.Close())
		}
	}
	background.Wait()
	return errors.Join(err, store.Close())
}
