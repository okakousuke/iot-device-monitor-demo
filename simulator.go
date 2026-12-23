package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"math"
	"net/http"
	"time"
)

// simulate は架空の機器として、公開APIへ温度とハートビートを1秒ごとに交互に送信する。
func simulate(ctx context.Context, m *Monitor, baseURL, token string) {
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	client := &http.Client{Timeout: 2 * time.Second, Transport: transport}
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for tick := 0; ; tick++ {
		ids, modes := m.Modes()
		for i, id := range ids {
			if ctx.Err() != nil {
				return
			}
			if modes[i] == ModeDown {
				continue
			}
			path, body := "/api/heartbeats", map[string]any{"deviceId": id}
			if tick%2 == 0 {
				path, body["temperature"] = "/api/readings", simulatedTemp(i, tick/2, modes[i])
			}
			if err := post(ctx, client, baseURL+path, token, body); err != nil && ctx.Err() == nil {
				log.Printf("シミュレーターの送信に失敗しました (%s): %v", id, err)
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

type statusError string

func (e statusError) Error() string { return string(e) }

func post(ctx context.Context, c *http.Client, url, token string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := c.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		return statusError(res.Status)
	}
	return nil
}
