package bytedance

import (
	"context"
	"fmt"

	"github.com/Sociaro-Research/open-media-gateway/internal/core"
	"github.com/Sociaro-Research/open-media-gateway/internal/modelcatalog"
)

func knownModel(id string) bool {
	if len(imageFormats(id)) > 0 {
		return true
	}
	switch id {
	case "seedance-1-0-pro-fast-251015", "seedance-1-0-lite-t2v-250428", "seedance-1-0-lite-i2v-250428", "seedance-1-0-pro-250528", "seedance-1-5-pro-251215", "dreamina-seedance-2-0-mini-260615", "dreamina-seedance-2-0-fast-260128", "dreamina-seedance-2-0-260128", "dreamina-seedance-2-5-260628", "dreamina-seedance-2-5-flash-261115":
		return true
	default:
		return false
	}
}

// seedance25 is the documented 2.5 series. Members share task semantics,
// not reference limits, resolutions or tariffs.
func seedance25(id string) bool {
	return id == "dreamina-seedance-2-5-260628" || id == "dreamina-seedance-2-5-flash-261115"
}

func (a *Adapter) ValidateRequest(ctx context.Context, r core.MediaRequest) error {
	// A manual call carries a serializer profile here. The connection boundary
	// checks its actual outgoing ID before profile substitution.
	if !core.IsManualCall(ctx) && modelcatalog.IsInactive("bytedance", r.Model, a.now()) {
		return core.ErrModelUnavailable
	}
	if seedance25(r.Model) && (r.Options.ReferenceMode == "first_frame" || r.Options.ReferenceMode == "first_last_frames") && r.Options.Ratio != "" && r.Options.Ratio != "adaptive" {
		return core.ErrOptionsInvalid
	}
	if err := core.ValidateReferenceURLs(describeModel(r.Model), r.Options); err != nil {
		return err
	}
	if core.IsManualCall(ctx) {
		return nil
	}
	// Seedance and Seedream have no speech or music input; never drop these silently.
	if o := r.Options; o.Voice != "" || o.Language != "" || o.Instructions != "" || o.Lyrics != "" || o.Gender != "" {
		return fmt.Errorf("%w: ByteDance models take no voice, language, instructions, lyrics or gender; omit them", core.ErrOptionsInvalid)
	}
	if knownModel(r.Model) && describeModel(r.Model).MediaType == "video" {
		if _, err := normalizeVideoDuration(describeModel(r.Model), r.Options.Duration); err != nil {
			return err
		}
	}
	return core.ValidateReferenceMode(describeModel(r.Model), r.Options)
}

// normalizeVideoDuration uses Gateway omission/zero for inference, never a native sentinel.
func normalizeVideoDuration(model core.MediaModel, duration int) (int, error) {
	if duration == 0 {
		if model.DurationMayBeInferred {
			return 0, nil
		}
		return model.DefaultDuration, nil
	}
	step := model.DurationStep
	if step <= 0 {
		step = 1
	}
	if duration < model.MinDuration || duration > model.MaxDuration || (duration-model.MinDuration)%step != 0 {
		return 0, core.ErrOptionsInvalid
	}
	return duration, nil
}
