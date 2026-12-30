package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"slices"
	"strconv"
	"sync"
	"time"
)

const keyVariable = "IOT_DEVICE_KEY" // 接続キーを渡す環境変数。引数はほかのプログラムから見えるため使わない

// clientMain は架空クライアントを動かす。サーバーとは別のプログラムとして、1台分の架空の温度を送る。
// 接続先は 127.0.0.1 に固定し、ほかのPCへは送れないようにする。
func clientMain(ctx context.Context, args []string, key string) error {
	fs := flag.NewFlagSet("client", flag.ContinueOnError)
	port := fs.Int("port", 8787, "サーバーのポート（接続先は 127.0.0.1 のみ）")
	device := fs.String("device", "D-01", "送信する機器のID")
	hot := fs.Bool("hot", false, "高温を送信する")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("不明な引数です: %q", fs.Arg(0))
	}
	if key == "" {
		return fmt.Errorf("環境変数 %s に、発行した接続キーを設定してください", keyVariable)
	}
	mode := ModeNormal
	if *hot {
		mode = ModeHot
	}
	client := newLocalClient()
	defer client.CloseIdleConnections()
	return runClient(ctx, &sender{
		client: client, baseURL: "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(*port)),
		device: *device, key: key, now: time.Now,
	}, mode, time.Second)
}

// runClient は interval ごとに測定して送る。通信できない間も測定を続けて保管し、つながったら古い順に送る。
// キーの失効や、同じ機器の別の接続が始まった場合など、待っても回復しないときは終わる。
func runClient(ctx context.Context, s *sender, mode Mode, interval time.Duration) error {
	index := max(0, slices.IndexFunc(defaultState().Devices, func(d *Device) bool { return d.ID == s.device }))
	ctx, stop := context.WithCancel(ctx)
	measured := make(chan struct{}, 1)
	var measuring sync.WaitGroup
	defer measuring.Wait()
	defer stop()
	measuring.Go(func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for step := 0; ; step++ {
			temp := simulatedTemp(index, step, mode)
			s.add(&temp)
			select {
			case measured <- struct{}{}:
			default: // 送信を待っている。次の flush でまとめて送る
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	})
	const (
		starting = iota
		connected
		lost
	)
	for state := starting; ; {
		select {
		case <-ctx.Done():
			return nil
		case <-measured:
		}
		err := s.flush(ctx)
		switch {
		case ctx.Err() != nil:
			return nil
		case permanent(err):
			return fmt.Errorf("%s の送信を終えます: %w", s.device, err)
		case err != nil && state != lost:
			log.Printf("%s を送信できません。測定を直近%d件まで保管し、送り直します: %v", s.device, maxUnsent, err)
			state = lost
		case err == nil && state != connected:
			log.Printf("%s がつながりました（接続 %d）", s.device, s.session)
			state = connected
		}
	}
}
