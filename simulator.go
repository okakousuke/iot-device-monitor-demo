package main

import (
	"context"
	"log"
	"math"
	"slices"
	"time"
)

// simulate は架空の機器として、公開APIへ温度とハートビートを1秒ごとに交互に送信する。
// 架空クライアントが送信する機器は対象にしない。
func simulate(ctx context.Context, m *Monitor, auth *Auth, baseURL string) {
	client := newLocalClient()
	defer client.CloseIdleConnections()
	senders := map[string]*sender{}
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for tick := 0; ; tick++ {
		ids, modes := m.Modes()
		clients := auth.clients()
		for i, id := range ids {
			if ctx.Err() != nil {
				return
			}
			if slices.Contains(clients, id) {
				delete(senders, id) // 戻ってきたときは、新しい接続から始める
				continue
			}
			if modes[i] == ModeDown {
				continue
			}
			s := senders[id]
			if s == nil {
				s = &sender{client: client, baseURL: baseURL, device: id, key: auth.deviceToken, now: time.Now}
				senders[id] = s
			}
			var temp *float64
			if tick%2 == 0 {
				v := simulatedTemp(i, tick/2, modes[i])
				temp = &v
			}
			s.add(temp)
			if err := s.flush(ctx); err != nil && ctx.Err() == nil {
				log.Printf("シミュレーターの送信に失敗しました (%s): %v", id, err)
				if permanent(err) {
					delete(senders, id)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func simulatedTemp(device, step int, mode Mode) float64 {
	n, i := float64(step), float64(device)
	temp := 36 + i*3 + 4*math.Sin(n/6+i) + 0.8*math.Sin(n*2.3+i)
	if mode == ModeHot {
		temp += 45
	}
	return math.Round(temp*10) / 10
}
