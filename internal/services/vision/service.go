package vision

import (
	"context"
	"fmt"

	vision "cloud.google.com/go/vision/v2/apiv1"
	visionpb "cloud.google.com/go/vision/v2/apiv1/visionpb"
	"go.uber.org/zap"
)

// Service wraps the Cloud Vision API client.
type Service struct {
	client *vision.ImageAnnotatorClient
	logger *zap.Logger
}

// AnalysisResult holds Vision API results for an image.
type AnalysisResult struct {
	Labels         []Label       `json:"labels"`
	SafeSearch     SafeSearch    `json:"safe_search"`
	Objects        []Object      `json:"objects"`
	Text           string        `json:"text,omitempty"`
	DominantColors []Color       `json:"dominant_colors"`
	Faces          []Face        `json:"faces"`
	IsSafe         bool          `json:"is_safe"`
}

type Label  struct { Description string  `json:"description"` Score float32 `json:"score"` }
type Object struct { Name        string  `json:"name"`        Score float32 `json:"score"` }
type Color  struct { Hex         string  `json:"hex"`         Score float32 `json:"score"` }
type Face   struct {
	JoyLikelihood    string `json:"joy"`
	AngerLikelihood  string `json:"anger"`
	SorrowLikelihood string `json:"sorrow"`
}
type SafeSearch struct {
	Adult    string `json:"adult"`
	Violence string `json:"violence"`
	Racy     string `json:"racy"`
	Spoof    string `json:"spoof"`
	Medical  string `json:"medical"`
}

var unsafeLikelihoods = map[string]bool{
	"LIKELY":      true,
	"VERY_LIKELY": true,
}

// New creates a new Cloud Vision service.
func New(ctx context.Context, logger *zap.Logger) (*Service, error) {
	client, err := vision.NewImageAnnotatorClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("creating vision client: %w", err)
	}
	return &Service{client: client, logger: logger}, nil
}

// AnalyzeBytes analyses an image from a raw byte slice.
func (s *Service) AnalyzeBytes(ctx context.Context, data []byte) (*AnalysisResult, error) {
	img := vision.NewImageFromReader(nil) // placeholder — use struct literal
	_ = img

	image := &visionpb.Image{Content: data}
	return s.annotate(ctx, image)
}

// AnalyzeGCS analyses an image directly from Cloud Storage.
// More efficient than downloading bytes first.
func (s *Service) AnalyzeGCS(ctx context.Context, gcsURI string) (*AnalysisResult, error) {
	image := &visionpb.Image{
		Source: &visionpb.ImageSource{GcsImageUri: gcsURI},
	}
	return s.annotate(ctx, image)
}

func (s *Service) annotate(ctx context.Context, image *visionpb.Image) (*AnalysisResult, error) {
	req := &visionpb.AnnotateImageRequest{
		Image: image,
		Features: []*visionpb.Feature{
			{Type: visionpb.Feature_LABEL_DETECTION, MaxResults: 20},
			{Type: visionpb.Feature_SAFE_SEARCH_DETECTION},
			{Type: visionpb.Feature_TEXT_DETECTION},
			{Type: visionpb.Feature_FACE_DETECTION, MaxResults: 5},
			{Type: visionpb.Feature_IMAGE_PROPERTIES},
			{Type: visionpb.Feature_OBJECT_LOCALIZATION, MaxResults: 10},
		},
	}

	resp, err := s.client.AnnotateImage(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("vision annotate: %w", err)
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("vision API error: %s", resp.Error.Message)
	}

	result := &AnalysisResult{}

	// Labels
	for _, l := range resp.LabelAnnotations {
		result.Labels = append(result.Labels, Label{
			Description: l.Description,
			Score:       l.Score,
		})
	}

	// Safe Search
	if ss := resp.SafeSearchAnnotation; ss != nil {
		result.SafeSearch = SafeSearch{
			Adult:    ss.Adult.String(),
			Violence: ss.Violence.String(),
			Racy:     ss.Racy.String(),
			Spoof:    ss.Spoof.String(),
			Medical:  ss.Medical.String(),
		}
		result.IsSafe = !unsafeLikelihoods[ss.Adult.String()] &&
			!unsafeLikelihoods[ss.Violence.String()] &&
			!unsafeLikelihoods[ss.Racy.String()]
	} else {
		result.IsSafe = true
	}

	// Text
	if len(resp.TextAnnotations) > 0 {
		result.Text = resp.TextAnnotations[0].Description
	}

	// Faces
	for _, f := range resp.FaceAnnotations {
		result.Faces = append(result.Faces, Face{
			JoyLikelihood:    f.JoyLikelihood.String(),
			AngerLikelihood:  f.AngerLikelihood.String(),
			SorrowLikelihood: f.SorrowLikelihood.String(),
		})
	}

	// Dominant colours
	if props := resp.ImagePropertiesAnnotation; props != nil && props.DominantColors != nil {
		for i, c := range props.DominantColors.Colors {
			if i >= 5 {
				break
			}
			if c.Color != nil {
				result.DominantColors = append(result.DominantColors, Color{
					Hex:   fmt.Sprintf("#%02x%02x%02x", int(c.Color.Red), int(c.Color.Green), int(c.Color.Blue)),
					Score: float32(c.Score),
				})
			}
		}
	}

	// Objects
	for _, o := range resp.LocalizedObjectAnnotations {
		result.Objects = append(result.Objects, Object{Name: o.Name, Score: o.Score})
	}

	s.logger.Debug("Vision analysis complete",
		zap.Int("labels", len(result.Labels)),
		zap.Bool("isSafe", result.IsSafe),
		zap.Int("objects", len(result.Objects)))

	return result, nil
}

// Close shuts down the Vision client.
func (s *Service) Close() {
	if s.client != nil {
		s.client.Close()
	}
}
