// Package vgenv connects the gateway to https://vgenv.com/en/minimax-h3-api.
package vgenv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Sociaro-Research/open-media-gateway/internal/catalogsync"
	"github.com/Sociaro-Research/open-media-gateway/internal/core"
	"github.com/Sociaro-Research/open-media-gateway/internal/providerkit"
)

type adapter struct {
	key    string
	client *http.Client
}

var tiers = []string{"swift", "fast", "standard", "enhanced", "quality"}
var ratios = []string{"16:9", "9:16", "1:1", "4:3", "3:4", "21:9"}
var validID = regexp.MustCompile("^[A-Za-z0-9_-]{1,200}$")

func catalog() []core.MediaModel {
	var models []core.MediaModel
	for _, tier := range tiers {
		models = append(models, core.MediaModel{ID: "base-" + tier, DisplayName: "vgenv Base " + tier, MediaType: "video", Resolutions: []string{"768p"}, Ratios: slices.Clone(ratios), MinDuration: 2, MaxDuration: 15, DefaultDuration: 5, SupportsImageInput: true, MaxReferenceInputs: 1, MaxOutputs: 1})
	}
	return models
}
func Definition() providerkit.Definition {
	return providerkit.Definition{ID: "vgenv", Name: "vgenv", Description: "Base 768p video from text or one first frame.", DefaultModel: "base-swift", ModelEnv: "VGENV_MODEL", Profiles: catalog,
		Fields:         []providerkit.Field{{Key: "api_key", Label: "API key", Secret: true, Required: true, Env: "VGENV_API_KEY"}},
		BillingHelp:    "Prepaid per output second. Check the project currency and tier at https://vgenv.com/pricing.",
		CatalogSources: []catalogsync.Source{{ID: "api", URL: "https://vgenv.com/en/minimax-h3-api", Parser: "document"}},
		Factory: func(c providerkit.Credentials, _ providerkit.Settings, client *http.Client) (core.MediaProvider, error) {
			if c.Get("api_key") == "" {
				return nil, errors.New("missing vgenv key")
			}
			if client == nil {
				client = &http.Client{Timeout: 30 * time.Second}
			}
			clone := *client
			clone.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			return &adapter{c.Get("api_key"), &clone}, nil
		}}
}
func (a *adapter) Name() string                                          { return "vgenv" }
func (a *adapter) ListModels(context.Context) ([]core.MediaModel, error) { return catalog(), nil }

type video struct {
	ID, Status string
	Output     struct{ URL string }
}

func (a *adapter) call(ctx context.Context, method, path, key string, body io.Reader) (video, error) {
	var v video
	req, err := http.NewRequestWithContext(ctx, method, "https://api.vgenv.com/v3/videos"+path, body)
	if err != nil {
		return v, err
	}
	req.Header.Set("Authorization", "Bearer "+a.key)
	if key != "" {
		req.Header.Set("Idempotency-Key", "omg-"+key)
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := a.client.Do(req)
	if err != nil {
		return v, err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return v, fmt.Errorf("vgenv HTTP %d", res.StatusCode)
	}
	err = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&v)
	return v, err
}
func https(s string) bool {
	u, e := url.Parse(s)
	return e == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil
}
func (a *adapter) Generate(ctx context.Context, r core.MediaRequest) (core.ProviderTask, error) {
	o := r.Options
	tier, ok := strings.CutPrefix(r.Model, "base-")
	if o.Duration == 0 {
		o.Duration = 5
	}
	if o.Ratio == "" {
		o.Ratio = "16:9"
	}
	if !validID.MatchString(r.TaskID) || !ok || !slices.Contains(tiers, tier) || strings.TrimSpace(r.Prompt) == "" || o.Duration < 2 || o.Duration > 15 || !slices.Contains(ratios, o.Ratio) || (o.Resolution != "" && o.Resolution != "768p") || len(o.ImageURLs) > 1 || len(o.AudioURLs)+len(o.VideoURLs) > 0 || o.OutputCount > 1 || len(o.Parameters) > 0 {
		return core.ProviderTask{}, errors.New("unsupported vgenv request")
	}
	b := map[string]any{"model": "base", "tier": tier, "prompt": r.Prompt, "duration": o.Duration, "aspect_ratio": o.Ratio, "resolution": "768p"}
	if len(o.ImageURLs) == 1 {
		if !https(o.ImageURLs[0]) {
			return core.ProviderTask{}, errors.New("expected HTTPS first frame")
		}
		b["image_url"] = o.ImageURLs[0]
	}
	data, err := json.Marshal(b)
	if err != nil {
		return core.ProviderTask{}, err
	}
	v, err := a.call(ctx, "POST", "", r.TaskID, bytes.NewReader(data))
	if err != nil {
		return core.ProviderTask{}, err
	}
	if !validID.MatchString(v.ID) {
		return core.ProviderTask{}, errors.New("invalid vgenv id")
	}
	return core.ProviderTask{ID: v.ID}, nil
}
func (a *adapter) GetTask(ctx context.Context, id string) (core.ProviderResult, error) {
	var out core.ProviderResult
	if !validID.MatchString(id) {
		return out, errors.New("invalid video id")
	}
	v, err := a.call(ctx, "GET", "/"+id, "", nil)
	if err != nil {
		return out, err
	}
	if v.ID != id {
		return out, errors.New("mismatched video id")
	}
	switch v.Status {
	case "preparing", "queued":
		out.Status = core.ProviderQueued
	case "running":
		out.Status = core.ProviderRunning
	case "succeeded":
		if !https(v.Output.URL) {
			return out, errors.New("missing video URL")
		}
		out.Status = core.ProviderSucceeded
		out.ResultURL = v.Output.URL
	case "failed", "cancelled":
		out.Status = core.ProviderFailed
		out.Error = "vgenv " + v.Status
	default:
		return out, errors.New("unknown vgenv state")
	}
	return out, nil
}
