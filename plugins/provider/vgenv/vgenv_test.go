package vgenv

import (
	"context"
	"github.com/Sociaro-Research/open-media-gateway/internal/core"
	"io"
	"net/http"
	"strings"
	"testing"
)

type transport func(*http.Request) (*http.Response, error)

func (t transport) RoundTrip(r *http.Request) (*http.Response, error) { return t(r) }
func TestVideo(t *testing.T) {
	a := adapter{"fixture", &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer fixture" || r.URL.Host != "api.vgenv.com" {
			t.Fatal("auth")
		}
		if r.Method == "POST" {
			b, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(b), `"tier":"swift"`) || r.Header.Get("Idempotency-Key") != "omg-task" {
				t.Fatal("create")
			}
		} else if r.URL.Path != "/v3/videos/vid" {
			t.Fatal("poll")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":"vid","status":"succeeded","output":{"url":"https://example.org/v.mp4"}}`))}, nil
	})}}
	ctx := context.Background()
	task, e := a.Generate(ctx, core.MediaRequest{TaskID: "task", Prompt: "Morning", Model: "base-swift"})
	if e != nil {
		t.Fatal(e)
	}
	out, e := a.GetTask(ctx, task.ID)
	if e != nil || out.Status != core.ProviderSucceeded || out.ResultURL == "" {
		t.Fatal(out, e)
	}
	if _, e = a.GetTask(ctx, "../"); e == nil {
		t.Fatal("invalid ID")
	}
}
