package webhook

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/discohaus/discopanel/internal/netguard"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
)

func TestCheckURL(t *testing.T) {
	bad := []string{"file:///etc/passwd", "gopher://x", "http://", "::nonsense", "discord.com/api"}
	good := []string{"https://discord.com/api/webhooks/1/abc", "http://192.168.1.4:8123/api/webhook/x", "http://localhost:8080/x"}
	for _, u := range bad {
		if CheckURL(u) == nil {
			t.Errorf("%q should be rejected", u)
		}
	}
	for _, u := range good {
		if err := CheckURL(u); err != nil {
			t.Errorf("%q rejected: %v", u, err)
		}
	}
}

func TestLoopbackNeedsAUrlThatNamesIt(t *testing.T) {
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("https_proxy", "")
	hits := 0
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusNoContent)
	}))
	defer local.Close()
	payload := BuildPayload(v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_SERVER_START, &v1.Server{Id: "s", Name: "s"}, nil)

	// Explicit loopback URL is allowed
	res := Deliver(context.Background(), &v1.WebhookTaskConfig{Url: local.URL}, payload)
	if !res.Success || hits != 1 {
		t.Fatalf("named loopback target: success=%v hits=%d err=%q", res.Success, hits, res.ErrorMessage)
	}

	// Block loopback access via aliased hostnames
	hidden := strings.Replace(local.URL, "127.0.0.1", "127.0.0.1.nip.invalid", 1)
	ctx := netguard.WithLoopback(context.Background(), TargetsLoopback(hidden))
	if err := netguard.DialControl(ctx, "tcp", strings.TrimPrefix(local.URL, "http://"), nil); err == nil {
		t.Error("dial to loopback must fail for a url that does not name it")
	}
	if hits != 1 {
		t.Errorf("blocked delivery still reached the listener, hits=%d", hits)
	}
}

func TestTemplateBlocksOOMAndJSONInjection(t *testing.T) {
	p := BuildPayload(v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_PLAYER_CHAT, &v1.Server{Id: "s", Name: `Srv "1"`}, map[string]string{
		"player": `Steve", "content": "@everyone`,
		"detail": "hi\", \"tts\": true\nline2\\end",
	})

	oomTemplates := []string{
		`{"content": "{{printf "%500000000s" "x"}}"}`,
		`{"content": "{{printf "%*s" 500000000 "x"}}"}`,
		`{"content": "{{printf "%.500000000f" 1.0}}"}`,
		`{"content": "{{$a := printf "%1024s" "x"}}{{$b := print $a $a $a $a $a $a $a $a}}{{$c := print $b $b $b $b $b $b $b $b}}{{print $c $c}}"}`,
		`{"content": "` + strings.Repeat("a", maxTemplateOutputBytes) + `"}`,
	}
	for i, tmpl := range oomTemplates {
		if _, err := renderTemplate(tmpl, p); err == nil {
			t.Errorf("oom template %d should be rejected", i)
		}
	}

	// Escape untrusted chat fields without breaking JSON templates
	tmpl := `{"content": "{{.player}} joined: {{.detail}}"}`
	for attempt := range 2 {
		out, err := renderTemplate(tmpl, p)
		if err != nil {
			t.Fatalf("attempt %d render failed: %v", attempt, err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(out, &decoded); err != nil {
			t.Fatalf("attempt %d invalid json %q: %v", attempt, out, err)
		}
		if len(decoded) != 1 {
			t.Fatalf("attempt %d injected extra json keys: %v", attempt, decoded)
		}
		want := `Steve", "content": "@everyone joined: hi", "tts": true` + "\n" + `line2\end`
		if decoded["content"] != want {
			t.Fatalf("attempt %d content=%q want %q", attempt, decoded["content"], want)
		}
	}

	// Provide json helper function for explicit serialization
	rawOut, err := renderTemplate(`{{json .}}`, p)
	if err != nil {
		t.Fatalf("json func render failed: %v", err)
	}
	var rawDecoded map[string]any
	if err := json.Unmarshal(rawOut, &rawDecoded); err != nil {
		t.Fatalf("json func invalid json: %v", err)
	}
	if rawDecoded["player"] != `Steve", "content": "@everyone` {
		t.Fatalf("json func player=%q", rawDecoded["player"])
	}
}

func TestDeliverRefusesRedirectsAndProtectsSignature(t *testing.T) {
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("https_proxy", "")

	targetHits := 0
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redirector.Close()

	payload := BuildPayload(v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_SERVER_START, &v1.Server{Id: "s", Name: "s"}, nil)
	res := Deliver(context.Background(), &v1.WebhookTaskConfig{
		Url:        redirector.URL,
		Secret:     "topsecret",
		MaxRetries: 0,
	}, payload)
	if res.Success {
		t.Fatalf("redirect delivery should fail")
	}
	if targetHits != 0 {
		t.Fatalf("redirect target received %d hits", targetHits)
	}

	var gotSig, gotCT, gotCustom string
	var gotBody []byte
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSig = r.Header.Get("X-DiscoPanel-Signature")
		gotCT = r.Header.Get("Content-Type")
		gotCustom = r.Header.Get("X-Custom")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer receiver.Close()

	res = Deliver(context.Background(), &v1.WebhookTaskConfig{
		Url:    receiver.URL,
		Secret: "topsecret",
		Headers: map[string]string{
			"X-DiscoPanel-Signature": "sha256=forged",
			"Content-Type":           "text/plain",
			"X-Custom":               "kept",
		},
	}, payload)
	if !res.Success {
		t.Fatalf("signed delivery failed: %s", res.ErrorMessage)
	}
	wantSig := "sha256=" + sign(gotBody, "topsecret")
	if gotSig != wantSig {
		t.Fatalf("signature=%q want %q", gotSig, wantSig)
	}
	if gotCT != "application/json" {
		t.Fatalf("content-type=%q want application/json", gotCT)
	}
	if gotCustom != "kept" {
		t.Fatalf("custom header=%q want kept", gotCustom)
	}

	// Strip forged signature header when no secret is configured
	gotSig = ""
	res = Deliver(context.Background(), &v1.WebhookTaskConfig{
		Url:     receiver.URL,
		Headers: map[string]string{"x-discopanel-signature": "sha256=forged"},
	}, payload)
	if !res.Success {
		t.Fatalf("unsigned delivery failed: %s", res.ErrorMessage)
	}
	if gotSig != "" {
		t.Fatalf("unsigned webhook kept forged signature %q", gotSig)
	}
}
