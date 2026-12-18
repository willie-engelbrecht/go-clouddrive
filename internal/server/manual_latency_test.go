//go:build manual

package server_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"go-clouddrive/internal/shared/proto"
)

func TestManualLatencyGaps(t *testing.T) {
	srv, hs := newTestServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go srv.Metrics.Run(ctx, srv.Store)
	c := login(t, srv, hs, "lat")
	conn, _, err := websocket.Dial(ctx, strings.Replace(hs.URL, "http", "ws", 1)+proto.APIPrefix+"/ws",
		&websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + c.session}}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	conn.CloseRead(ctx) // answer pings
	time.Sleep(50 * time.Second)

	rows, _ := srv.Store.MetricsSince(ctx, time.Now().Add(-2*time.Minute))
	for _, r := range rows {
		l := "nil"
		if r.AvgLatencyMS != nil {
			l = fmt.Sprintf("%.2f", *r.AvgLatencyMS)
		}
		t.Logf("row %s lat %s", r.TS.Local().Format("15:04:05"), l)
	}
	hc := adminClient(t, hs)
	for _, dev := range []string{"0", "1"} {
		resp, err := hc.Get(hs.URL + "/admin/api/stream?range=1h&device=" + dev)
		if err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				var e struct {
					Series struct {
						TS      []int64    `json:"ts"`
						Latency []*float64 `json:"latency"`
					} `json:"series"`
				}
				json.Unmarshal([]byte(d), &e)
				n := len(e.Series.TS)
				var out []string
				for i := n - 8; i < n; i++ {
					v := "null"
					if e.Series.Latency[i] != nil {
						v = fmt.Sprintf("%.2f", *e.Series.Latency[i])
					}
					out = append(out, time.UnixMilli(e.Series.TS[i]).Format("15:04:05")+"="+v)
				}
				t.Logf("device %s: %s", dev, strings.Join(out, "  "))
				break
			}
		}
		resp.Body.Close()
	}
}
