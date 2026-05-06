package translation

import (
	"context"
	"fmt"

	translate "cloud.google.com/go/translate/apiv3"
	translatepb "cloud.google.com/go/translate/apiv3/translatepb"
	"go.uber.org/zap"

	"github.com/your-org/gcp-go-platform/internal/config"
)

// Service wraps the Cloud Translation API v3 client.
type Service struct {
	client    *translate.TranslationClient
	parent    string // "projects/{project}/locations/{location}"
	logger    *zap.Logger
}

// Result holds a translation result.
type Result struct {
	TranslatedText   string `json:"translated_text"`
	DetectedLanguage string `json:"detected_language,omitempty"`
	TargetLanguage   string `json:"target_language"`
	Model            string `json:"model,omitempty"`
}

// DetectedLanguage holds a language detection result.
type DetectedLanguage struct {
	LanguageCode string  `json:"language_code"`
	Confidence   float32 `json:"confidence"`
}

// New creates a new Cloud Translation service.
func New(ctx context.Context, cfg *config.Config, logger *zap.Logger) (*Service, error) {
	client, err := translate.NewTranslationClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("creating translation client: %w", err)
	}

	return &Service{
		client: client,
		parent: fmt.Sprintf("projects/%s/locations/global", cfg.GCP.ProjectID),
		logger: logger,
	}, nil
}

// Translate translates a single text string.
func (s *Service) Translate(ctx context.Context, text, targetLanguage, sourceLanguage string) (*Result, error) {
	req := &translatepb.TranslateTextRequest{
		Parent:             s.parent,
		Contents:           []string{text},
		TargetLanguageCode: targetLanguage,
		MimeType:           "text/plain",
		Model:              fmt.Sprintf("%s/models/general/nmt", s.parent),
	}
	if sourceLanguage != "" {
		req.SourceLanguageCode = sourceLanguage
	}

	resp, err := s.client.TranslateText(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("translating text: %w", err)
	}
	if len(resp.Translations) == 0 {
		return nil, fmt.Errorf("no translations returned")
	}

	t := resp.Translations[0]
	s.logger.Debug("Text translated",
		zap.String("target", targetLanguage),
		zap.String("detected", t.DetectedLanguageCode))

	return &Result{
		TranslatedText:   t.TranslatedText,
		DetectedLanguage: t.DetectedLanguageCode,
		TargetLanguage:   targetLanguage,
		Model:            t.Model,
	}, nil
}

// BatchTranslate translates multiple texts in one API call.
func (s *Service) BatchTranslate(ctx context.Context, texts []string, targetLanguage, sourceLanguage string) ([]*Result, error) {
	if len(texts) == 0 {
		return nil, nil
	}

	req := &translatepb.TranslateTextRequest{
		Parent:             s.parent,
		Contents:           texts,
		TargetLanguageCode: targetLanguage,
		MimeType:           "text/plain",
	}
	if sourceLanguage != "" {
		req.SourceLanguageCode = sourceLanguage
	}

	resp, err := s.client.TranslateText(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("batch translating: %w", err)
	}

	results := make([]*Result, len(resp.Translations))
	for i, t := range resp.Translations {
		results[i] = &Result{
			TranslatedText:   t.TranslatedText,
			DetectedLanguage: t.DetectedLanguageCode,
			TargetLanguage:   targetLanguage,
		}
	}
	return results, nil
}

// DetectLanguage returns the most likely language(s) for the given text.
func (s *Service) DetectLanguage(ctx context.Context, text string) ([]*DetectedLanguage, error) {
	resp, err := s.client.DetectLanguage(ctx, &translatepb.DetectLanguageRequest{
		Parent:   s.parent,
		MimeType: "text/plain",
		Source:   &translatepb.DetectLanguageRequest_Content{Content: text},
	})
	if err != nil {
		return nil, fmt.Errorf("detecting language: %w", err)
	}

	results := make([]*DetectedLanguage, len(resp.Languages))
	for i, l := range resp.Languages {
		results[i] = &DetectedLanguage{
			LanguageCode: l.LanguageCode,
			Confidence:   float32(l.Confidence),
		}
	}
	return results, nil
}

// SupportedLanguages returns languages supported by the Translation API.
func (s *Service) SupportedLanguages(ctx context.Context, displayLanguage string) ([]*translatepb.SupportedLanguage, error) {
	resp, err := s.client.GetSupportedLanguages(ctx, &translatepb.GetSupportedLanguagesRequest{
		Parent:              s.parent,
		DisplayLanguageCode: displayLanguage,
		Model:               fmt.Sprintf("%s/models/general/nmt", s.parent),
	})
	if err != nil {
		return nil, fmt.Errorf("getting supported languages: %w", err)
	}
	return resp.Languages, nil
}

// Close shuts down the Translation client.
func (s *Service) Close() {
	if s.client != nil {
		s.client.Close()
	}
}
