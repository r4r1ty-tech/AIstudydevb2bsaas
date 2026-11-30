package bbb

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"golang.org/x/net/websocket"
)

func TestSFUAudioSessionStopSendsStopBeforeClose(t *testing.T) {
	t.Parallel()

	gotCh := make(chan map[string]any, 4)
	srv := httptest.NewServer(websocket.Handler(func(ws *websocket.Conn) {
		defer ws.Close()
		var raw string
		for {
			if err := websocket.Message.Receive(ws, &raw); err != nil {
				return
			}
			var msg map[string]any
			if json.Unmarshal([]byte(raw), &msg) == nil {
				gotCh <- msg
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ws, err := websocket.Dial(wsURL, "", srv.URL)
	if err != nil {
		t.Fatalf("websocket.Dial: %v", err)
	}

	_, cancel := context.WithCancel(context.Background())
	readDone := make(chan struct{})
	close(readDone)

	as := &sfuAudioSession{
		sfuWS:    ws,
		readDone: readDone,
		cancel:   cancel,
	}

	as.stop()
	// Повторный вызов stop() безопасен и не шлёт дубликат.
	as.stop()

	select {
	case msg := <-gotCh:
		if msg["id"] != "stop" || msg["type"] != "audio" || msg["role"] != "recv" {
			t.Fatalf("неожиданное сообщение stop: %+v", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("сервер не получил сообщение stop до закрытия соединения")
	}

	if !as.closed.Load() {
		t.Fatal("после stop() флаг closed должен быть true")
	}
}

// startListenOnlySFU — минимальный bbb-webrtc-sfu: подтверждает подписку и
// гонит Opus, как настоящий сервер.
func startListenOnlySFU(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/bigbluebutton/api/stuns", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{})
	})
	mux.Handle("/bbb-webrtc-sfu", websocket.Handler(func(ws *websocket.Conn) {
		defer func() { _ = ws.Close() }()
		pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
		if err != nil {
			return
		}
		defer func() { _ = pc.Close() }()

		track, err := webrtc.NewTrackLocalStaticSample(
			webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2},
			"audio", "sfu-stream",
		)
		if err != nil {
			return
		}
		if _, err := pc.AddTrack(track); err != nil {
			return
		}

		done := make(chan struct{})
		defer close(done)
		var started sync.Once
		pc.OnICEConnectionStateChange(func(st webrtc.ICEConnectionState) {
			if st != webrtc.ICEConnectionStateConnected && st != webrtc.ICEConnectionStateCompleted {
				return
			}
			started.Do(func() {
				go func() {
					ticker := time.NewTicker(20 * time.Millisecond)
					defer ticker.Stop()
					for {
						select {
						case <-done:
							return
						case <-ticker.C:
							_ = track.WriteSample(media.Sample{Data: []byte{0xF8, 0xFF, 0xFE}, Duration: 20 * time.Millisecond})
						}
					}
				}()
			})
		})

		for {
			var raw string
			if err := websocket.Message.Receive(ws, &raw); err != nil {
				return
			}
			var msg map[string]any
			if json.Unmarshal([]byte(raw), &msg) != nil {
				continue
			}
			switch msg["id"] {
			case "ping":
				_ = websocket.Message.Send(ws, `{"id":"pong"}`)
			case "start":
				offer, err := pc.CreateOffer(nil)
				if err != nil {
					return
				}
				gatherDone := webrtc.GatheringCompletePromise(pc)
				if err := pc.SetLocalDescription(offer); err != nil {
					return
				}
				<-gatherDone
				resp, _ := json.Marshal(map[string]any{
					"id": "startResponse", "type": "audio", "role": "recv",
					"response": "accepted", "sdpAnswer": pc.LocalDescription().SDP,
				})
				_ = websocket.Message.Send(ws, string(resp))
			case "subscriberAnswer":
				sdp, _ := msg["sdpOffer"].(string)
				if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: sdp}); err != nil {
					return
				}
				_ = websocket.Message.Send(ws, `{"type":"audio","id":"webRTCAudioSuccess","success":"MEDIA_FLOWING"}`)
			case "stop":
				return
			}
		}
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func testAudioSession(t *testing.T, srv *httptest.Server, role Role) *directSession {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	sessCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return &directSession{
		req:          JoinReq{Role: role},
		client:       &http.Client{Timeout: 5 * time.Second},
		dialFn:       (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		ctx:          sessCtx,
		cancel:       cancel,
		inRoom:       true,
		baseURL:      srv.URL,
		wsHost:       u.Host,
		finalURL:     u,
		sessionToken: "tok",
	}
}

// RolePresence тоже поднимает listen-only: RTP читается без записи, а Close
// закрывает PeerConnection.
func TestPresenceListenOnlyAudioAndClose(t *testing.T) {
	srv := startListenOnlySFU(t)
	s := testAudioSession(t, srv, RolePresence)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if !s.EnsureAudio(ctx) {
		t.Fatal("RolePresence: listen-only не поднялся")
	}
	s.audioMu.Lock()
	as := s.audioSess
	s.audioMu.Unlock()
	if as == nil {
		t.Fatal("RolePresence: audio session is nil")
	}
	deadline := time.Now().Add(3 * time.Second)
	for s.RTPPackets() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if s.RTPPackets() == 0 {
		t.Fatal("RolePresence: RTP не пришёл")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if !as.closed.Load() {
		t.Fatal("RolePresence: audio session не остановлен в Close")
	}
	if st := as.pc.ConnectionState(); st != webrtc.PeerConnectionStateClosed {
		t.Fatalf("RolePresence: peer connection state=%s", st)
	}
}

// Без SFU/STUN присутствие не падает и не висит: аудио просто не поднялось.
func TestPresenceListenOnlyWithoutSFUFailsSoft(t *testing.T) {
	srv := httptest.NewServer(http.NewServeMux())
	t.Cleanup(srv.Close)
	s := testAudioSession(t, srv, RolePresence)

	start := time.Now()
	if s.EnsureAudio(context.Background()) {
		t.Fatal("без SFU listen-only не должен считаться поднятым")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("без SFU ждали %s — слишком долго", d.Round(time.Millisecond))
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}
