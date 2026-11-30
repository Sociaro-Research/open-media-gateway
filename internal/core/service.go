package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Sociaro-Research/open-media-gateway/internal/identity"
	"github.com/Sociaro-Research/open-media-gateway/internal/markup"
	"github.com/Sociaro-Research/open-media-gateway/internal/webhookurl"
)

var (
	ErrPromptRequired      = errors.New("prompt is required")
	ErrPromptTooLong       = errors.New("prompt exceeds the selected model limits")
	ErrModelRequired       = errors.New("model is required")
	ErrModelUnavailable    = errors.New("selected model is not available for this provider")
	ErrOptionsInvalid      = errors.New("media options are not supported by the selected model")
	ErrCostLimitInvalid    = errors.New("max_expected_cost_usd must not be negative")
	ErrProviderUnavailable = errors.New("selected provider is not configured")
	ErrWebhookInvalid      = webhookurl.ErrDestination
	ErrIdempotencyKey      = errors.New("Idempotency-Key must not exceed 200 characters")
	ErrIdempotencyConflict = errors.New("Idempotency-Key was already used with a different request")
)

type TaskService struct {
	admissionScope   AdmissionScopeResolver
	resourceResolver ReferenceResourceResolver
	directory        ProviderDirectory
	repo             TaskRepository
	queue            TaskQueue
	provider         string
	model            string
	providers        map[string]MediaProvider
	providerDefaults map[string]string
	now              func() time.Time
	accounting       bool
}

func NewTaskService(repo TaskRepository, queue TaskQueue, provider, defaultModel string) *TaskService {
	return &TaskService{
		repo: repo, queue: queue, provider: provider, model: defaultModel,
		providers:        map[string]MediaProvider{provider: nil},
		providerDefaults: map[string]string{provider: defaultModel}, now: time.Now,
	}
}

func NewTaskServiceWithProviders(repo TaskRepository, queue TaskQueue, available map[string]MediaProvider, defaults map[string]string, defaultProvider string) *TaskService {
	return &TaskService{
		repo: repo, queue: queue, provider: defaultProvider, model: defaults[defaultProvider],
		providers: available, providerDefaults: defaults, now: time.Now,
	}
}

// EnableAccounting requires a server quote for every new generation.
func (s *TaskService) EnableAccounting() { s.accounting = true }

// ValidateMediaRequest uses the admission contract without quoting, reserving,
// persisting or enqueueing a task. Templates use it before publishing and when
// advertising compatible models, including connection-specific native rules.
func (s *TaskService) ValidateMediaRequest(ctx context.Context, input CreateMediaInput) error {
	validation := *s
	validation.accounting = false
	task, err := validation.prepare(ctx, input, "")
	if err == nil {
		return task.AdmissionError
	}
	return err
}

func (s *TaskService) CreateMediaRequest(ctx context.Context, input CreateMediaInput, idempotencyKey string) (Task, error) {
	intent := AdmissionIntent(ctx)
	if intent == "" {
		original := input
		original.Options.OverrideSound = nil
		original.Options.ReferenceSources = nil
		original.Options.ReferenceMediaEvidence = nil
		original.Options.ResourceSnapshots = nil
		original.Options.ResourceCreation = nil
		var e error
		operation := "core-generation"
		if workflow, ok := ctx.Value(preparationWorkflowKey{}).(preparationWorkflow); ok {
			operation = requestHash(operation, workflow.provider, workflow.model, workflow.operation, workflow.subtype)
		}
		intent, e = FingerprintAdmissionIntent(ctx, operation, struct {
			Input    CreateMediaInput
			Template json.RawMessage
		}{original, input.TemplateSnapshot})
		if e != nil {
			return Task{}, e
		}
	}
	if accepted, found, e := s.RecoverAcceptedIntent(ctx, idempotencyKey, intent); e != nil || found {
		return accepted, e
	}
	task, err := s.prepare(ctx, input, idempotencyKey)
	if err != nil {
		// Another request may have committed this exact intent while preparation ran.
		if accepted, found, e := s.RecoverAcceptedIntent(ctx, idempotencyKey, intent); e != nil || found {
			return accepted, e
		}
		return Task{}, err
	}
	task.AdmissionIntent = intent
	hashOptions := task.Options
	hashOptions.OverrideSound = nil // Resolved storage is not client request identity.
	hashOptions.ReferenceMediaEvidence = nil
	hashOptions.ReferenceSources = nil
	hashOptions.ResourceSnapshots = nil
	hashOptions.ResourceCreation = nil
	encodedOptions, _ := json.Marshal(hashOptions)
	webhookURL := ""
	if task.WebhookURL != nil {
		webhookURL = *task.WebhookURL
	}
	hash := requestHash(task.Provider, task.Model, task.MediaType, task.Prompt, webhookURL, string(encodedOptions))
	hash = requestHash(hash, identity.ActorID(ctx))
	if workflow, ok := ctx.Value(preparationWorkflowKey{}).(preparationWorkflow); ok {
		hash = requestHash(hash, "media-input-preparation", workflow.provider, workflow.model, workflow.operation, workflow.subtype)
	}
	if len(input.TemplateSnapshot) > 0 {
		hash = requestHash(hash, string(input.TemplateSnapshot))
	}
	// Preserve existing request hashes when optional project metadata is absent.
	if task.ProjectID != "" {
		hash = requestHash(hash, task.ProjectID)
	}
	if task.ProviderOwnerID != task.OwnerID || task.StorageOwnerID != task.OwnerID {
		hash = requestHash(hash, task.ProviderOwnerID, task.StorageOwnerID)
	}
	stored, _, err := s.repo.CreateOrGet(ctx, task, idempotencyKey, hash)
	if err != nil {
		// Unwrapped: the API echoes validation errors (project, options) to the caller as-is.
		return Task{}, err
	}
	if stored.Status == TaskQueued || stored.Status == TaskRunning {
		if err := s.queue.Enqueue(ctx, stored.ID); err == nil {
			_ = s.repo.MarkEnqueued(ctx, stored.ID)
		}
	}
	return stored, nil
}

func (s *TaskService) prepare(ctx context.Context, input CreateMediaInput, idempotencyKey string) (Task, error) {
	if input.ProjectID != "" {
		if _, err := uuid.Parse(input.ProjectID); err != nil {
			return Task{}, ErrProjectInvalid
		}
	}
	if input.MaxExpectedUSD != nil && *input.MaxExpectedUSD < 0 {
		return Task{}, ErrCostLimitInvalid
	}
	prompt := strings.TrimSpace(input.Prompt)
	if len([]rune(prompt)) > MaxReviewedPromptCharacters {
		return Task{}, &promptValidationError{fmt.Sprintf("has %d Unicode code points; maximum %d at request parsing. Shorten the prompt and check the selected model's effective limit, which may be lower", len([]rune(prompt)), MaxReviewedPromptCharacters)}
	}
	provider := strings.ToLower(strings.TrimSpace(input.Provider))
	if provider == "" {
		provider = s.provider
	}
	providerAdapter, ok := s.providerFor(ctx, provider)
	if !ok {
		return Task{}, ErrProviderUnavailable
	}
	if availability, ok := providerAdapter.(ProviderAvailability); ok {
		enabled, configured, err := availability.Availability(ctx)
		if err != nil || !enabled || !configured {
			return Task{}, ErrProviderUnavailable
		}
	}
	scope, hasScope, scopeErr := s.admissionConnection(ctx, provider)
	if hasScope {
		if scopeErr != nil || scope.ID != provider || scope.OwnerID != identity.ProviderOwnerID(ctx) || scope.Revision == "" {
			if input.AdmissionError == nil {
				input.AdmissionError = ErrProviderUnavailable
			}
		} else {
			ctx = WithProviderConnectionScope(WithProviderRevision(ctx, scope.Revision), scope)
		}
	}
	model := strings.TrimSpace(input.Model)
	if model == "" {
		model = s.providerDefaults[provider]
	}
	if strings.TrimSpace(model) == "" {
		return Task{}, ErrModelRequired
	}
	descriptor, found := s.findModel(ctx, provider, model)
	if !found {
		return Task{}, ErrModelUnavailable
	}
	if !descriptor.Manual && descriptor.PromptPolicy != nil && descriptor.PromptPolicy.PreserveWhitespace {
		prompt = input.Prompt
	}
	if err := ValidatePromptPolicy(descriptor, prompt); err != nil {
		return Task{}, err
	}
	mediaType := strings.ToLower(strings.TrimSpace(input.MediaType))
	if mediaType == "" {
		mediaType = descriptor.MediaType
	}
	if mediaType == "" {
		mediaType = "video"
	}
	if descriptor.MediaType != "" && mediaType != descriptor.MediaType {
		return Task{}, ErrModelUnavailable
	}
	if strings.TrimSpace(prompt) == "" && !descriptor.NoPrompt && !descriptor.PromptOptional && !(mediaType == "music" && descriptor.SupportsLyrics && strings.TrimSpace(input.Options.Lyrics) != "") {
		return Task{}, ErrPromptRequired
	}
	if descriptor.NoPrompt && prompt != "" {
		return Task{}, fmt.Errorf("%w: this model does not accept a prompt", ErrOptionsInvalid)
	}
	if input.Options.OverrideSoundID != "" && mediaType != "video" {
		return Task{}, fmt.Errorf("%w: Override Sound requires video output", ErrOptionsInvalid)
	}
	if err := ValidateResourceReferenceIntent(descriptor, input.Options); err != nil {
		return Task{}, err
	}
	input.Options.ResourceSnapshots = nil
	var resourceError error
	if len(input.Options.ResourceReferences) > 0 {
		if s.resourceResolver == nil {
			resourceError = fmt.Errorf("%w: resource resolver unavailable", ErrOptionsInvalid)
		} else {
			if resolver, ok := s.resourceResolver.(SessionActionResolver); ok && input.Options.SessionAction != nil {
				input.Options.ResourceSnapshots, resourceError = resolver.ResolveSessionAction(ctx, provider, CloneSessionAction(input.Options.SessionAction), append([]ResourceReference(nil), input.Options.ResourceReferences...))
			} else {
				input.Options.ResourceSnapshots, resourceError = s.resourceResolver.ResolveResourceReferences(ctx, provider, append([]ResourceReference(nil), input.Options.ResourceReferences...))
			}
		}
		if resourceError != nil && input.AdmissionError == nil {
			input.AdmissionError = resourceError
		}
	}
	input.Options.ResourceCreation = CloneResourceCreation(input.ResourceCreation)
	input.Options.ReferenceMediaEvidence = nil
	input.Options.ReferenceSources = slices.Clone(input.ReferenceSources)
	if input.ResourceCreation != nil {
		input.Options.ReferenceSources = append(input.Options.ReferenceSources, input.ResourceCreation.ReferenceSources...)
	}
	if input.ReferenceEvidence != nil {
		input.Options.ReferenceMediaEvidence = CloneInputMediaEvidence(input.ReferenceEvidence)
	}
	options, err := normalizeModelOptions(descriptor, input.Options, resourceError != nil || input.AdmissionError != nil)
	if err != nil {
		return Task{}, err
	}
	if validator, ok := providerAdapter.(RequestValidator); ok && input.AdmissionError == nil {
		if err := validator.ValidateRequest(ctx, MediaRequest{Prompt: prompt, Model: model, Options: options.ProviderOptions()}); err != nil {
			return Task{}, err
		}
	}
	webhookURL := strings.TrimSpace(input.WebhookURL)
	if webhookURL != "" {
		if webhookurl.Validate(webhookURL) != nil {
			return Task{}, ErrWebhookInvalid
		}
	}
	if len(idempotencyKey) > 200 {
		return Task{}, ErrIdempotencyKey
	}

	now := s.now().UTC()
	task := Task{
		AdmissionError:   input.AdmissionError,
		TemplateSnapshot: append(json.RawMessage(nil), input.TemplateSnapshot...),
		ProjectID:        input.ProjectID,
		PublicModel:      input.PublicModel,
		ID:               uuid.NewString(),
		OwnerID:          identity.OwnerID(ctx),
		ActorID:          identity.ActorID(ctx),
		OrganizationID:   identity.OrganizationFromContext(ctx).ID,
		ProviderOwnerID:  identity.ProviderOwnerID(ctx), StorageOwnerID: identity.StorageOwnerID(ctx),
		APIKeyID:                   identity.APIKeyID(ctx),
		Status:                     TaskQueued,
		ProviderIdentity:           scope.Revision,
		ProviderSettingsVersion:    scope.SettingsVersion,
		ProviderCatalogFingerprint: scope.CatalogFingerprint,
		Provider:                   provider,
		Model:                      model,
		MediaType:                  mediaType,
		Prompt:                     prompt,
		Options:                    options,
		CreatedAt:                  now,
		UpdatedAt:                  now,
	}
	if webhookURL != "" {
		task.WebhookURL = &webhookURL
	}
	if workflow, ok := ctx.Value(preparationWorkflowKey{}).(preparationWorkflow); ok {
		task.PreparationConsumer = workflow.model
		task.PreparationConsumerPublic = workflow.publicModel
	}
	task.RequireCost = s.accounting
	if s.accounting && input.AdmissionError == nil {
		if quoter, ok := providerAdapter.(CostQuoter); ok {
			cost, fingerprint, err := quoter.Quote(ctx, descriptor, MediaRequest{TaskID: task.ID, Prompt: prompt, Model: model, Options: options.ProviderOptions()})
			if err == nil && !HasVerifiedQuantityUnknownTariff(cost) {
				err = ErrPricingUnavailable
			}
			// A missing quote is rejected transactionally only for a NEW task, so an
			// idempotent retry can still return its original acceptance after a tariff change.
			if err != nil && !errors.Is(err, ErrPricingUnavailable) {
				return Task{}, err
			}
			if err == nil {
				if task.ProviderIdentity != "" && fingerprint != "" && task.ProviderIdentity != fingerprint {
					task.AdmissionError = ErrProviderChanged
				} else {
					task.Cost = &cost
					if fingerprint != "" {
						task.ProviderIdentity = fingerprint
					}
				}
			}
		} else if ProviderIsFree(providerAdapter) {
			cost := FreeCost(now)
			task.Cost = &cost
		}
		task.RequireCost = true
	}
	task.MaxExpectedUSD = input.MaxExpectedUSD
	return task, nil
}

func (s *TaskService) Estimate(ctx context.Context, input CreateMediaInput) (CostEstimate, error) {
	if checker, ok := s.repo.(interface {
		ValidateProject(context.Context, string) error
	}); ok {
		if e := checker.ValidateProject(ctx, input.ProjectID); e != nil {
			return CostEstimate{}, e
		}
	}
	task, err := s.prepare(ctx, input, "")
	if err != nil {
		return CostEstimate{}, err
	}
	if task.AdmissionError != nil {
		return CostEstimate{}, task.AdmissionError
	}
	if task.Cost == nil {
		return CostEstimate{}, ErrPricingUnavailable
	}
	if rates, ok := s.repo.(MarkupReader); ok {
		if err := rates.ApplyMarkup(ctx, &task); err != nil {
			return CostEstimate{}, err
		}
	}
	estimate := CostEstimate{Cost: *task.Cost, CanGenerate: true}
	if task.APIKeyID != nil {
		if budgets, ok := s.repo.(BudgetReader); ok {
			estimate.WeeklyLimitUSD, estimate.RemainingUSD, err = budgets.Budget(ctx, *task.APIKeyID, task.CreatedAt)
			if err != nil && !(errors.Is(err, ErrPricingUnavailable) && task.Cost.ExpectedUSD == 0 && !task.Cost.QuantityUnknown) {
				return CostEstimate{}, err
			}
			estimate.CanGenerate = estimate.RemainingUSD == nil || *estimate.RemainingUSD > 0
		}
	}
	return estimate, nil
}

func (s *TaskService) normalizeOptions(descriptor MediaModel, options MediaOptions) (MediaOptions, error) {
	return NormalizeModelOptions(descriptor, options)
}

// NormalizeModelOptions shares admission defaults and validation with Templates.
// NormalizeReferenceOptions reuses those settings checks while references are
// still being assembled. Only input minima are deferred; capability, maxima,
// settings and video-dependent output constraints remain enforced.
func NormalizeReferenceOptions(descriptor MediaModel, options MediaOptions) (MediaOptions, error) {
	descriptor.RequiresImageInput = false
	descriptor.RequiresVideoInput = false
	descriptor.RequiresAudioInput = false
	descriptor.MinImageInputs = 0
	modes := append([]ReferenceMode(nil), ReferenceModesFor(descriptor)...)
	for i := range modes {
		modes[i].MinImages = 0
		modes[i].MinVideos = 0
		modes[i].MinAudios = 0
		modes[i].MinVisuals = 0
		modes[i].RequiresVisual = false
	}
	descriptor.ReferenceModes = modes
	return NormalizeModelOptions(descriptor, options)
}

func NormalizeModelOptions(descriptor MediaModel, options MediaOptions) (MediaOptions, error) {
	return normalizeModelOptions(descriptor, options, false)
}
func normalizeModelOptions(descriptor MediaModel, options MediaOptions, deferResourceLookup bool) (MediaOptions, error) {
	if options.OutputCount != 0 && (descriptor.MediaType != "image" || options.OutputCount < 1 || options.OutputCount > max(1, descriptor.MaxOutputs)) {
		return MediaOptions{}, optionError("output_count", fmt.Sprintf("must be between 1 and %d for image output; omit it for other media types", max(1, descriptor.MaxOutputs)))
	}
	if options.OutputCount == 1 {
		options.OutputCount = 0
	}
	options.SessionAction = CloneSessionAction(options.SessionAction)
	if err := ValidateSessionAction(descriptor, options, deferResourceLookup); err != nil {
		return MediaOptions{}, err
	}
	options.ResourceIntent = CloneResourceIntent(options.ResourceIntent)
	options.ResourceCreation = CloneResourceCreation(options.ResourceCreation)
	if err := ValidateResourceCreationIntent(descriptor, options, deferResourceLookup); err != nil {
		return MediaOptions{}, err
	}
	options.ResourceReferences = slices.Clone(options.ResourceReferences)
	options.ResourceSnapshots = slices.Clone(options.ResourceSnapshots)
	for i := range options.ResourceSnapshots {
		options.ResourceSnapshots[i].Session = CloneMediaSession(options.ResourceSnapshots[i].Session)
		options.ResourceSnapshots[i].Sources = CloneResourceSources(options.ResourceSnapshots[i].Sources)
	}
	options.ReferenceRoles = maps.Clone(options.ReferenceRoles)
	options.ReferenceMediaEvidence = CloneInputMediaEvidence(options.ReferenceMediaEvidence)
	options.ReferenceVoices = maps.Clone(options.ReferenceVoices)
	options.ImageURLs = slices.Clone(options.ImageURLs)
	options.VideoURLs = slices.Clone(options.VideoURLs)
	options.AudioURLs = slices.Clone(options.AudioURLs)
	if err := ValidateTimeoutSeconds(options.TimeoutSeconds); err != nil {
		return MediaOptions{}, fmt.Errorf("%w: %v", ErrOptionsInvalid, err)
	}
	var err error
	options.Parameters, err = NormalizeParameters(descriptor.Parameters, options.Parameters)
	if err != nil {
		return MediaOptions{}, err
	}
	for _, control := range []struct {
		field   string
		value   *string
		choices []string
	}{{"quality", &options.Quality, descriptor.Qualities}, {"background", &options.Background, descriptor.Backgrounds}} {
		if *control.value == "" && len(control.choices) > 0 {
			*control.value = control.choices[0]
		}
		if *control.value != "" && !slices.Contains(control.choices, *control.value) {
			return MediaOptions{}, optionChoices(control.field, control.choices)
		}
	}
	if len(options.VideoURLs) > 0 {
		if options.VideoURL != "" && options.VideoURL != options.VideoURLs[0] {
			return MediaOptions{}, optionError("video_urls", "conflicts with video_url; use the same first reference")
		}
		options.VideoURL = options.VideoURLs[0]
	}
	if len(options.AudioURLs) > 0 {
		if options.AudioURL != "" && options.AudioURL != options.AudioURLs[0] {
			return MediaOptions{}, optionError("audio_urls", "conflicts with audio_url; use the same first reference")
		}
		options.AudioURL = options.AudioURLs[0]
	}
	for _, refs := range []struct {
		field string
		urls  []string
	}{{"video_urls", options.Videos()}, {"audio_urls", options.Audios()}} {
		for i, url := range refs.urls {
			if url == "" {
				return MediaOptions{}, optionError(fmt.Sprintf("%s.%d", refs.field, i), "must be a nonempty media reference")
			}
		}
	}
	if err := ValidateReferenceURLs(descriptor, options); err != nil {
		return MediaOptions{}, err
	}
	if err := ValidateResourceReferenceIntent(descriptor, options); err != nil {
		return MediaOptions{}, err
	}
	if err := ValidateResourceReferences(descriptor, options); !deferResourceLookup && err != nil {
		return MediaOptions{}, err
	}
	// Mutable resource lookup can fail after an accepted request (for example
	// after deletion). Preserve its immutable intent for repository idempotency;
	// AdmissionError still rejects every new request before provider submission.
	deferredResources := deferResourceLookup && len(options.ResourceReferences) > 0 && len(options.ResourceSnapshots) == 0
	if !deferredResources {
		if err := ValidateReferenceRoles(descriptor, options); err != nil {
			return MediaOptions{}, err
		}
		if err := ValidateReferenceMode(descriptor, options); err != nil {
			return MediaOptions{}, err
		}
	}
	if descriptor.NoSeed && options.Seed != nil {
		return MediaOptions{}, optionError("seed", "is not supported by this model; omit it")
	}
	if descriptor.MaxSeed > 0 && options.Seed != nil && *options.Seed > descriptor.MaxSeed {
		return MediaOptions{}, optionError("seed", fmt.Sprintf("must not exceed %d", descriptor.MaxSeed))
	}
	if descriptor.NoWatermark && options.Watermark != nil {
		return MediaOptions{}, optionError("watermark", "is not supported by this model; omit it")
	}
	if descriptor.NoLanguage && options.Language != "" {
		return MediaOptions{}, optionError("language", "is not supported by this model; omit it")
	}
	if descriptor.NoInstructions && options.Instructions != "" {
		return MediaOptions{}, optionError("instructions", "is not supported by this model; omit it")
	}
	if !descriptor.SupportsLyrics && options.Lyrics != "" {
		return MediaOptions{}, optionError("lyrics", "is not supported by this model; omit it")
	}
	if descriptor.AudioAlwaysOn {
		if options.GenerateAudio != nil && !*options.GenerateAudio {
			return MediaOptions{}, optionError("generate_audio", "must be true or omitted; this model always generates audio")
		}
		enabled := true
		options.GenerateAudio = &enabled
	}
	counts, countErr := CountMediaInputs(descriptor, options)
	if countErr != nil && !deferResourceLookup {
		return MediaOptions{}, countErr
	}
	if countErr == nil {
		if descriptor.RequiresAudioInput && counts.Audios == 0 {
			return MediaOptions{}, optionError("audio_urls", "requires at least one audio reference")
		}
		if !descriptor.SupportsAudioInput && counts.Audios > 0 {
			return MediaOptions{}, optionError("audio_urls", "is not supported by this model; remove audio references")
		}
		if descriptor.RequiresVideoInput && counts.Videos == 0 {
			return MediaOptions{}, optionError("video_urls", "requires at least one video reference")
		}
		if !descriptor.SupportsVideoInput && counts.Videos > 0 {
			return MediaOptions{}, optionError("video_urls", "is not supported by this model; remove video references")
		}
		if descriptor.RequiresImageInput && counts.Images == 0 {
			return MediaOptions{}, optionError("image_urls", "requires at least one image reference")
		}
		if descriptor.MinImageInputs > 0 && counts.Images < descriptor.MinImageInputs {
			return MediaOptions{}, optionError("image_urls", fmt.Sprintf("requires at least %d image references", descriptor.MinImageInputs))
		}
		if !descriptor.SupportsImageInput && counts.Images > 0 {
			return MediaOptions{}, optionError("image_urls", "is not supported by this model; remove image references")
		}
		if descriptor.MaxImageInputs > 0 && counts.Images > descriptor.MaxImageInputs {
			return MediaOptions{}, optionError("image_urls", fmt.Sprintf("accepts at most %d image references", descriptor.MaxImageInputs))
		}
	}

	if options.NegativePrompt != "" && !descriptor.SupportsNegativePrompt {
		return MediaOptions{}, optionError("negative_prompt", "is not supported by this model; omit it")
	}
	switch descriptor.MediaType {
	case "image":
		if len(descriptor.Resolutions) == 0 && options.Resolution != "" {
			return MediaOptions{}, optionChoices("resolution", descriptor.Resolutions)
		}
		if options.Resolution == "" && len(descriptor.Resolutions) > 0 {
			options.Resolution = descriptor.Resolutions[0]
		}
		if len(descriptor.Resolutions) > 0 && !slices.Contains(descriptor.Resolutions, options.Resolution) {
			return MediaOptions{}, optionChoices("resolution", descriptor.Resolutions)
		}
	case "speech":
		resourceVoice := hasVoiceResourceIntent(descriptor, options)
		if resourceVoice && options.Voice != "" {
			return MediaOptions{}, optionError("voice", "conflicts with a saved voice reference; omit voice or remove the saved voice reference")
		}
		if !descriptor.SupportsVoice && options.Voice != "" {
			return MediaOptions{}, optionError("voice", "is not supported by this model; omit it")
		}
		if !resourceVoice && descriptor.SupportsVoice && strings.TrimSpace(options.Voice) == "" {
			if len(descriptor.Voices) > 0 {
				options.Voice = descriptor.Voices[0]
			}
		}
		if !resourceVoice && descriptor.RequiresVoice && strings.TrimSpace(options.Voice) == "" {
			return MediaOptions{}, optionError("voice", "is required; choose a voice advertised by this model")
		}
		if !resourceVoice && len(descriptor.Voices) > 0 && !slices.Contains(descriptor.Voices, options.Voice) {
			return MediaOptions{}, optionChoices("voice", descriptor.Voices)
		}
	case "music":
		if descriptor.SupportsGender && options.Gender == "" {
			options.Gender = "female"
		}
		if descriptor.SupportsGender && options.Gender != "female" && options.Gender != "male" {
			return MediaOptions{}, optionChoices("gender", []string{"female", "male"})
		}
		if !descriptor.SupportsGender && options.Gender != "" {
			return MediaOptions{}, optionChoices("gender", nil)
		}
		fallthrough
	case "audio":
		if descriptor.DurationFromInput && options.Duration != 0 {
			return MediaOptions{}, optionError("duration", "follows the input media; omit it")
		}
		if !descriptor.DurationFromInput && descriptor.MaxDuration > 0 {
			if options.Duration == 0 {
				options.Duration = descriptor.DefaultDuration
			}
			if options.Duration < descriptor.MinDuration || options.Duration > descriptor.MaxDuration ||
				(descriptor.DurationStep > 0 && options.Duration != 0 && (options.Duration-descriptor.MinDuration)%descriptor.DurationStep != 0) {
				return MediaOptions{}, durationError(descriptor)
			}
		}
	default:
		options, err = normalizeVideoOptions(descriptor, options)
		if err != nil {
			return MediaOptions{}, err
		}
	}
	if options.Format == "" && len(descriptor.Formats) > 0 {
		options.Format = descriptor.Formats[0]
	}
	if len(descriptor.Formats) > 0 && !slices.Contains(descriptor.Formats, options.Format) {
		return MediaOptions{}, optionChoices("format", descriptor.Formats)
	}
	if descriptor.MediaType != "video" && options.Seed != nil && (*options.Seed < 0 || *options.Seed > 2147483647) {
		return MediaOptions{}, optionError("seed", "must be between 0 and 2147483647")
	}
	return options, nil
}

func normalizeVideoOptions(descriptor MediaModel, options MediaOptions) (MediaOptions, error) {
	for _, mode := range ReferenceModesFor(descriptor) {
		if mode.ID == options.ReferenceMode && len(mode.Ratios) > 0 {
			descriptor.Ratios = mode.Ratios
			break
		}
	}
	if options.Resolution == "" {
		if len(descriptor.Resolutions) > 0 {
			options.Resolution = descriptor.Resolutions[0]
		}
	}
	if options.Ratio == "" && !descriptor.RatioMayBeInferred {
		if slices.Contains(descriptor.Ratios, "16:9") {
			options.Ratio = "16:9"
		} else if len(descriptor.Ratios) > 0 {
			options.Ratio = descriptor.Ratios[0]
		}
	}
	if descriptor.DurationFromInput {
		if options.Duration != 0 {
			return MediaOptions{}, optionError("duration", "follows the input video; omit it")
		}
	} else if options.Duration == 0 && !descriptor.DurationMayBeInferred {
		options.Duration = descriptor.DefaultDuration
	}
	if len(descriptor.Resolutions) > 0 && !slices.Contains(descriptor.Resolutions, options.Resolution) {
		return MediaOptions{}, optionChoices("resolution", descriptor.Resolutions)
	}
	if (len(descriptor.Ratios) > 0 && !(descriptor.RatioMayBeInferred && options.Ratio == "") && !slices.Contains(descriptor.Ratios, options.Ratio)) || (len(descriptor.Ratios) == 0 && options.Ratio != "") {
		return MediaOptions{}, optionChoices("ratio", descriptor.Ratios)
	}
	if (!descriptor.DurationFromInput && !(descriptor.DurationMayBeInferred && options.Duration == 0) && (options.Duration < descriptor.MinDuration || options.Duration > descriptor.MaxDuration)) || (descriptor.DurationStep > 0 && options.Duration != 0 && (options.Duration-descriptor.MinDuration)%descriptor.DurationStep != 0) {
		return MediaOptions{}, durationError(descriptor)
	}
	if options.GenerateAudio != nil && *options.GenerateAudio && !descriptor.SupportsAudio {
		return MediaOptions{}, optionError("generate_audio", "must be false or omitted; this model does not generate audio")
	}
	if options.Draft != nil && *options.Draft {
		if !descriptor.SupportsDraft {
			return MediaOptions{}, optionError("draft", "must be false or omitted; this model does not support drafts")
		}
		if len(descriptor.DraftResolutions) > 0 && !slices.Contains(descriptor.DraftResolutions, options.Resolution) {
			return MediaOptions{}, optionError("resolution", "for draft output must be one of: "+strings.Join(descriptor.DraftResolutions, ", "))
		}
	}
	if options.CameraFixed != nil && !descriptor.SupportsCameraFixed {
		return MediaOptions{}, optionError("camera_fixed", "is not supported by this model; omit it")
	}
	if options.ReturnLastFrame != nil && *options.ReturnLastFrame && !descriptor.SupportsLastFrame {
		return MediaOptions{}, optionError("return_last_frame", "must be false or omitted; this model does not return the last frame")
	}
	if options.Seed != nil && (*options.Seed < 0 || *options.Seed > 4294967295) {
		return MediaOptions{}, optionError("seed", "must be between 0 and 4294967295")
	}
	return options, nil
}

func validateOptionalURL(value string) error {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https" && parsed.Scheme != "data") || (parsed.Scheme != "data" && parsed.Host == "") || parsed.User != nil {
		return ErrOptionsInvalid
	}
	return nil
}

func (s *TaskService) findModel(ctx context.Context, provider, model string) (MediaModel, bool) {
	if preparation, ok := s.preparationModel(ctx, provider, model); ok {
		return preparation, true
	}
	providerAdapter, _ := s.providerFor(ctx, provider)
	if providerAdapter == nil {
		return fallbackMediaModel(model), true
	}
	if catalog, ok := providerAdapter.(ModelCatalog); ok {
		models, err := catalog.ListModels(ctx)
		if err != nil {
			return MediaModel{}, false
		}
		for _, item := range models {
			if item.ID == model && MediaGenerationModel(item) {
				return item, true
			}
		}
		return MediaModel{}, false
	}
	if model == s.providerDefaults[provider] {
		return fallbackMediaModel(model), true
	}
	return MediaModel{}, false
}

// ProviderModels returns the available generation models for one catalog ID,
// before customer pricing, artwork and organization model grants are applied.
func (s *TaskService) ProviderModels(ctx context.Context, id string) []MediaModel {
	provider, ok := s.providerFor(ctx, id)
	// Directory lookups may resolve legacy aliases that the catalog does not list.
	if !ok || (s.directory != nil && (provider == nil || provider.Name() != id)) {
		return nil
	}
	return s.catalogModels(ctx, id, provider)
}

func (s *TaskService) catalogModels(ctx context.Context, id string, provider MediaProvider) []MediaModel {
	if availability, ok := provider.(ProviderAvailability); ok {
		enabled, configured, err := availability.Availability(ctx)
		if err != nil || !enabled || !configured {
			return nil
		}
	}
	var models []MediaModel
	if catalog, ok := provider.(ModelCatalog); ok {
		var err error
		models, err = catalog.ListModels(ctx)
		if err != nil {
			return nil
		}
	} else {
		models = []MediaModel{fallbackMediaModel(s.providerDefaults[id])}
	}
	return MediaGenerationModels(uniqueModels(models, ""))
}

func (s *TaskService) ListProviders(ctx context.Context) []ProviderDescriptor {
	available := s.providers
	if s.directory != nil {
		var err error
		available, err = s.directory.Providers(ctx)
		if err != nil {
			return nil
		}
	}
	// Load the complete policy once; model-specific resolution stays in memory.
	var policy markup.Policy
	var markupErr error
	reader, hasPolicy := s.repo.(markup.Reader)
	shared := identity.ProviderOwnerID(ctx) == identity.SharedOwnerID
	if shared && hasPolicy {
		policy, markupErr = reader.MarkupPolicy(ctx, identity.OwnerID(ctx))
	}
	ids := make([]string, 0, len(available))
	for id := range available {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	result := make([]ProviderDescriptor, 0, len(ids))
	for _, id := range ids {
		defaultModel := s.providerDefaults[id]
		models := s.catalogModels(ctx, id, available[id])
		if len(models) == 0 {
			continue
		}
		if !slices.ContainsFunc(models, func(m MediaModel) bool { return m.ID == defaultModel }) {
			defaultModel = models[0].ID
		}
		for i := range models {
			if models[i].Pricing.ReferenceQuote == nil {
				if identity.ProviderOwnerID(ctx) == identity.SharedOwnerID && !ProviderIsFree(available[id]) {
					models[i].Pricing = MediaModelPricing{}
				}
				continue
			}
			cost := *models[i].Pricing.ReferenceQuote
			cost.MarkupPercent = 0
			priceMarkupErr := markupErr
			if shared {
				if hasPolicy {
					if policy.Company.Version > 0 {
						cost.MarkupPercent = policy.Resolve(id, models[i].ID).Percent
					}
				} else if rates, ok := s.repo.(MarkupReader); ok {
					quote := Task{OwnerID: identity.OwnerID(ctx), ProviderOwnerID: identity.ProviderOwnerID(ctx), Provider: id, Model: models[i].ID, Cost: &cost}
					priceMarkupErr = rates.ApplyMarkup(ctx, &quote)
				} else {
					priceMarkupErr = ErrPricingUnavailable
				}
			}
			if cost.QuantityUnknown && priceMarkupErr == nil {
				models[i].Pricing.ReferenceQuote = &cost
				continue
			}
			amount, priceErr := cost.CustomerExpected()
			if priceMarkupErr != nil || priceErr != nil {
				models[i].Pricing = MediaModelPricing{}
				continue
			}
			models[i].Pricing.ReferenceQuote = &cost
			models[i].Pricing.ReferencePriceUSD = float64(amount) / 1_000_000
		}
		name := id

		if presentation, ok := available[id].(interface{ DisplayName() string }); ok {
			name = presentation.DisplayName()
		}
		descriptor := ProviderDescriptor{
			ID: id, Name: name, Live: !ProviderIsFree(available[id]), CredentialsConfigured: true,
			DefaultModel: defaultModel, Models: models,
		}
		if artwork, ok := available[id].(interface {
			ProviderIcon(context.Context) (string, bool)
		}); ok {
			descriptor.IconURL, descriptor.IconMonochrome = artwork.ProviderIcon(ctx)
		}
		result = append(result, descriptor)
	}
	return result
}

func uniqueModels(values []MediaModel, preferred string) []MediaModel {
	seen := make(map[string]bool, len(values)+1)
	result := make([]MediaModel, 0, len(values)+1)
	for _, value := range values {
		if value.ID != "" && !seen[value.ID] {
			result = append(result, value)
			seen[value.ID] = true
		}
	}
	if preferred != "" && !seen[preferred] {
		result = append(result, fallbackMediaModel(preferred))
	}
	slices.SortStableFunc(result, func(a, b MediaModel) int {
		if a.CatalogDate() != b.CatalogDate() {
			return strings.Compare(b.CatalogDate(), a.CatalogDate())
		}
		return strings.Compare(a.ID, b.ID)
	})
	return result
}

func fallbackMediaModel(id string) MediaModel {
	return MediaModel{
		ID: id, DisplayName: id, MediaType: "video",
		Resolutions: []string{"480p", "720p", "1080p"},
		Ratios:      []string{"16:9", "9:16", "1:1", "4:3", "3:4", "21:9"},
		MinDuration: 2, MaxDuration: 12, DefaultDuration: 5,
		Pricing: MediaModelPricing{ReferenceDescription: "Price unknown"},
	}
}

func requestHash(values ...string) string {
	hash := sha256.New()
	for _, value := range values {
		_, _ = hash.Write([]byte(value))
		_, _ = hash.Write([]byte{0})
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func (s *TaskService) GetTask(ctx context.Context, id string) (Task, error) {
	if _, err := uuid.Parse(id); err != nil {
		return Task{}, ErrTaskNotFound
	}
	return s.repo.Get(ctx, id)
}

func (s *TaskService) ListTasks(ctx context.Context, limit int) ([]Task, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	return s.repo.ListRecent(ctx, limit)
}

func (s *TaskService) Info() ServiceInfo {
	return ServiceInfo{Provider: s.provider, Model: s.model, Live: !ProviderIsFree(s.providers[s.provider])}
}

func (s *TaskService) BillingStatus(ctx context.Context) ([]BillingStatus, error) {
	if reader, ok := s.repo.(interface {
		BillingStatus(context.Context) ([]BillingStatus, error)
	}); ok {
		return reader.BillingStatus(ctx)
	}
	return []BillingStatus{}, nil
}

func ProviderIsFree(p MediaProvider) bool {
	v, ok := p.(interface{ IsFree() bool })
	return ok && v.IsFree()
}

// ListTasksPage filters authors in the repository before pagination.
func (s *TaskService) ListTasksPage(ctx context.Context, limit, offset int) ([]Task, error) {
	if repo, ok := s.repo.(interface {
		ListRecentPage(context.Context, int, int) ([]Task, error)
	}); ok {
		return repo.ListRecentPage(ctx, limit, offset)
	}
	tasks, err := s.repo.ListRecent(ctx, limit+offset)
	if err != nil {
		return nil, err
	}
	if offset >= len(tasks) {
		return []Task{}, nil
	}
	return tasks[offset:], nil
}
