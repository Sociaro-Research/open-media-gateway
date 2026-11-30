package core

import (
	"errors"
	"testing"
)

// Only music models advertise supports_gender; elsewhere gender must be refused
// by name instead of reaching an adapter that may ignore it.
func TestGenderIsRefusedWhereTheModelHasNoGender(t *testing.T) {
	for _, model := range []MediaModel{
		{MediaType: "video", Resolutions: []string{"720p"}, Ratios: []string{"16:9"}, MinDuration: 5, MaxDuration: 5, DefaultDuration: 5},
		{MediaType: "image"},
		{MediaType: "speech"},
		{MediaType: "music"},
	} {
		_, err := NormalizeModelOptions(model, MediaOptions{Gender: "female"})
		var detail *OptionValidationError
		if !errors.Is(err, ErrOptionsInvalid) || !errors.As(err, &detail) || detail.Field != "gender" {
			t.Errorf("%s: gender accepted or not named: %v", model.MediaType, err)
		}
	}
	options, err := NormalizeModelOptions(MediaModel{MediaType: "music", SupportsGender: true}, MediaOptions{Gender: "male"})
	if err != nil || options.Gender != "male" {
		t.Fatal("supported gender changed", options.Gender, err)
	}
}
