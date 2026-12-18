package vercel

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

func (a *Adaptor) GetRequestURL(info *relaycommon.RelayInfo) (string, error) {
	if info.RelayFormat != types.RelayFormatDecision {
		return a.Adaptor.GetRequestURL(info)
	}
	path, _, _ := strings.Cut(info.RequestURLPath, "?")
	upstreamPath := constant.OpenAIDecisionsPath
	if path == constant.TypeSafeSystemOnePath {
		upstreamPath = "/typesafe/v1/systemone"
	}
	// Use only the fixed upstream path: Gemini's inbound key never goes to Vercel.
	return strings.TrimRight(info.ChannelBaseUrl, "/") + upstreamPath, nil
}

func (a *Adaptor) SetupRequestHeader(c *gin.Context, req *http.Header, info *relaycommon.RelayInfo) error {
	if err := a.Adaptor.SetupRequestHeader(c, req, info); err != nil {
		return err
	}
	if info.RelayFormat == types.RelayFormatDecision {
		req.Set("Content-Type", "application/json")
		req.Set("Accept", "application/json")
	}
	return nil
}

func (a *Adaptor) DoRequest(c *gin.Context, info *relaycommon.RelayInfo, body io.Reader) (any, error) {
	if info.RelayFormat != types.RelayFormatDecision {
		return a.Adaptor.DoRequest(c, info, body)
	}
	return channel.DoApiRequest(a, c, info, body)
}

const (
	maxDecisionQuestions     = 400
	maxDecisionResponseBytes = 8 << 20
)

// ReadDecisionResponse validates and writes a response for the relay or probe.
func ReadDecisionResponse(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response, request []byte) (*dto.Usage, *types.NewAPIError) {
	if resp == nil {
		return nil, types.NewOpenAIError(errors.New("missing decision response"), types.ErrorCodeBadResponse, http.StatusBadGateway)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		bounded := *resp
		bounded.Body = io.NopCloser(io.LimitReader(resp.Body, 64<<10))
		apiErr := service.RelayErrorHandler(c.Request.Context(), &bounded, false)
		service.ResetStatusCode(apiErr, c.GetString("status_code_mapping"))
		return nil, apiErr
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDecisionResponseBytes+1))
	if err != nil || len(data) > maxDecisionResponseBytes {
		return nil, types.NewOpenAIError(errors.New("could not read bounded decision response"), types.ErrorCodeReadResponseBodyFailed, http.StatusBadGateway)
	}
	path := c.Request.URL.Path
	body, usage, err := ParseDecisionResponse(path, request, data)
	if err != nil {
		return nil, types.NewOpenAIError(fmt.Errorf("invalid upstream decision response: %w", err), types.ErrorCodeBadResponseBody, http.StatusBadGateway)
	}
	info.SetFirstResponseTime()
	c.Header("Content-Type", "application/json")
	if path == constant.GeminiDecisionsPath {
		// The body was rewritten; don't reuse body-dependent headers.
		service.IOCopyBytesGracefully(c, nil, body)
	} else {
		service.IOCopyBytesGracefully(c, resp, body)
	}
	return usage, nil
}

type geminiQuestion struct {
	Type         string          `json:"type"`
	Instructions string          `json:"instructions"`
	Criteria     json.RawMessage `json:"criteria"`
}

type decisionChoice struct {
	Value       string  `json:"value"`
	Description *string `json:"description,omitempty"`
}

type decisionLevel struct {
	Label string `json:"label"`
}

type decisionQuestion struct {
	Type         string           `json:"type"`
	Name         string           `json:"name"`
	Instructions string           `json:"instructions"`
	Choices      []decisionChoice `json:"choices,omitempty"`
	Levels       []decisionLevel  `json:"levels,omitempty"`
}

// BuildDecisionRequest translates Gemini to the documented OpenAI-compatible
// route. Preserve the native OpenAI and TypeSafe payloads and rewrite only model.
func BuildDecisionRequest(path string, data []byte, model string) ([]byte, error) {
	var body map[string]json.RawMessage
	if err := common.Unmarshal(data, &body); err != nil || body == nil {
		return nil, errors.New("decision request must be a JSON object")
	}
	if strings.TrimSpace(model) == "" {
		return nil, errors.New("decision model is required")
	}
	modelJSON, err := common.Marshal(model)
	if err != nil {
		return nil, err
	}
	body["model"] = modelJSON
	if path == constant.GeminiDecisionsPath {
		for key := range body {
			switch key {
			case "model", "input", "questions":
			default:
				return nil, errors.New("unsupported Gemini decision request field")
			}
		}
		input, err := convertGeminiDecisionInput(body["input"])
		if err != nil {
			return nil, err
		}
		questions, err := convertGeminiDecisionQuestions(body["questions"])
		if err != nil {
			return nil, err
		}
		return common.Marshal(map[string]any{"model": model, "input": input, "questions": questions})
	}
	return common.Marshal(body)
}

// ValidateDecisionTarget prevents per-request Gateway fallbacks from routing to
// a different model than the one New API authorized and reserved quota for.
func ValidateDecisionTarget(body []byte, model string) error {
	var request struct {
		Model           string `json:"model"`
		ProviderOptions struct {
			Gateway struct {
				Models json.RawMessage `json:"models"`
			} `json:"gateway"`
		} `json:"providerOptions"`
	}
	if err := common.Unmarshal(body, &request); err != nil || request.Model != model {
		return errors.New("decision request must use the selected upstream model")
	}
	if models := bytes.TrimSpace(request.ProviderOptions.Gateway.Models); len(models) > 0 {
		var fallbackModels []json.RawMessage
		if common.Unmarshal(models, &fallbackModels) != nil || len(fallbackModels) != 0 {
			return errors.New("per-request decision model fallbacks are not supported")
		}
	}
	return nil
}

func convertGeminiDecisionInput(raw json.RawMessage) (any, error) {
	var text *string
	if common.Unmarshal(raw, &text) == nil && text != nil {
		return *text, nil
	}
	var parts []struct {
		Type       string `json:"type"`
		Text       string `json:"text"`
		MimeType   string `json:"mime_type"`
		Data       string `json:"data"`
		URI        string `json:"uri"`
		Resolution string `json:"resolution"`
	}
	if err := common.Unmarshal(raw, &parts); err != nil || len(parts) == 0 {
		return nil, errors.New("Gemini decision input must be text or an array of parts")
	}
	content := make([]map[string]string, 0, len(parts))
	images := 0
	for _, part := range parts {
		switch part.Type {
		case "text":
			content = append(content, map[string]string{"type": "input_text", "text": part.Text})
		case "image":
			images++
			if images > 128 || part.URI != "" || part.Data == "" || !strings.HasPrefix(part.MimeType, "image/") || strings.ContainsAny(part.MimeType, ";,\r\n") {
				return nil, errors.New("Gemini decisions over Vercel require inline image data and allow up to 128 images")
			}
			item := map[string]string{"type": "input_image", "image_url": "data:" + part.MimeType + ";base64," + part.Data}
			switch part.Resolution {
			case "", "MEDIA_RESOLUTION_UNSPECIFIED":
			case "MEDIA_RESOLUTION_LOW":
				item["detail"] = "low"
			case "MEDIA_RESOLUTION_HIGH":
				item["detail"] = "high"
			default:
				return nil, errors.New("Gemini image resolution has no Vercel Decisions equivalent")
			}
			content = append(content, item)
		default:
			return nil, errors.New("Gemini decisions over Vercel support text and inline images only")
		}
	}
	return []map[string]any{{"role": "user", "content": content}}, nil
}

func convertGeminiDecisionQuestions(raw json.RawMessage) ([]decisionQuestion, error) {
	var questions map[string]geminiQuestion
	if err := common.Unmarshal(raw, &questions); err != nil || len(questions) == 0 || len(questions) > maxDecisionQuestions {
		return nil, fmt.Errorf("Gemini decisions require 1 to %d named questions", maxDecisionQuestions)
	}
	names := make([]string, 0, len(questions))
	for name := range questions {
		names = append(names, name)
	}
	slices.Sort(names)
	out := make([]decisionQuestion, 0, len(names))
	for _, name := range names {
		q := questions[name]
		result := decisionQuestion{Type: q.Type, Name: name, Instructions: q.Instructions}
		switch q.Type {
		case "noul":
			result.Type = "predicate"
			var criteria struct {
				True  string `json:"true_description"`
				False string `json:"false_description"`
			}
			if len(q.Criteria) > 0 && common.Unmarshal(q.Criteria, &criteria) != nil {
				return nil, errors.New("invalid Gemini noul criteria")
			}
			parts := []string{q.Instructions}
			if criteria.True != "" {
				parts = append(parts, "Criteria for true:\n"+criteria.True)
			}
			if criteria.False != "" {
				parts = append(parts, "Criteria for false:\n"+criteria.False)
			}
			result.Instructions = strings.TrimSpace(strings.Join(parts, "\n\n"))
		case "choice":
			var criteria map[string]*string
			if common.Unmarshal(q.Criteria, &criteria) != nil || len(criteria) == 0 || len(criteria) > 255 {
				return nil, errors.New("Gemini choice requires 1 to 255 criteria")
			}
			values := make([]string, 0, len(criteria))
			for value := range criteria {
				values = append(values, value)
			}
			slices.Sort(values)
			for _, value := range values {
				result.Choices = append(result.Choices, decisionChoice{Value: value, Description: criteria[value]})
			}
		case "score":
			var criteria []string
			if common.Unmarshal(q.Criteria, &criteria) != nil || len(criteria) < 2 || len(criteria) > 10 {
				return nil, errors.New("Gemini score over Vercel requires 2 to 10 levels")
			}
			for _, level := range criteria {
				result.Levels = append(result.Levels, decisionLevel{Label: level})
			}
		default:
			return nil, errors.New("unsupported Gemini decision question type")
		}
		out = append(out, result)
	}
	return out, nil
}

type decisionResponse struct {
	Answers json.RawMessage `json:"answers"`
	Usage   *struct {
		Input  *int64 `json:"input_tokens"`
		Output *int64 `json:"output_tokens"`
	} `json:"usage"`
}

// ParseDecisionResponse checks billable usage before returning a successful
// response. A missing or invalid usage object must not be mistaken for free usage.
func ParseDecisionResponse(path string, request, data []byte) ([]byte, *dto.Usage, error) {
	var response decisionResponse
	if err := common.Unmarshal(data, &response); err != nil || response.Usage == nil || response.Usage.Input == nil || response.Usage.Output == nil {
		return nil, nil, errors.New("missing decision token usage")
	}
	in, out := *response.Usage.Input, *response.Usage.Output
	if in < 0 || out < 0 || in > common.MaxQuota || out > common.MaxQuota-in || in+out == 0 {
		return nil, nil, errors.New("invalid decision token usage")
	}
	usage := &dto.Usage{PromptTokens: int(in), CompletionTokens: int(out), TotalTokens: int(in + out)}
	if path == constant.GeminiDecisionsPath {
		translated, err := geminiDecisionResponse(request, response.Answers, usage)
		return translated, usage, err
	}
	if path == constant.TypeSafeSystemOnePath {
		var answers map[string]json.RawMessage
		if err := common.Unmarshal(response.Answers, &answers); err != nil || len(answers) == 0 {
			return nil, nil, errors.New("missing System One answers")
		}
	} else {
		var answers []json.RawMessage
		if err := common.Unmarshal(response.Answers, &answers); err != nil || len(answers) == 0 {
			return nil, nil, errors.New("missing OpenAI decision answers")
		}
	}
	return data, usage, nil
}

func geminiDecisionResponse(request, rawAnswers []byte, usage *dto.Usage) ([]byte, error) {
	var sent struct {
		Questions []decisionQuestion `json:"questions"`
	}
	var upstream []struct {
		Name          string          `json:"name"`
		Type          string          `json:"type"`
		Probability   *float64        `json:"probability"`
		Choice        json.RawMessage `json:"choice"`
		Score         *float64        `json:"score"`
		Confidence    *float64        `json:"confidence"`
		Probabilities []struct {
			Value       json.RawMessage `json:"value"`
			Probability float64         `json:"probability"`
		} `json:"probabilities"`
	}
	if common.Unmarshal(request, &sent) != nil || common.Unmarshal(rawAnswers, &upstream) != nil || len(upstream) == 0 || len(upstream) != len(sent.Questions) {
		return nil, errors.New("decision answers do not match the submitted questions")
	}
	answers := make(map[string]any, len(upstream))
	blocked := 0
	for i, answer := range upstream {
		question := sent.Questions[i]
		if answer.Name != question.Name {
			return nil, errors.New("unexpected decision answer name")
		}
		if answer.Type == "refusal" {
			blocked++
			continue
		}
		if answer.Type != question.Type {
			return nil, errors.New("unexpected decision answer type")
		}
		result := map[string]any{"type": answer.Type}
		if answer.Confidence != nil {
			result["confidence"] = *answer.Confidence
		}
		switch answer.Type {
		case "predicate":
			if answer.Probability == nil || *answer.Probability < 0 || *answer.Probability > 1 {
				return nil, errors.New("invalid decision predicate probability")
			}
			result["type"], result["noul"] = "noul", *answer.Probability
		case "choice", "score":
			probabilities := make(map[string]float64, len(answer.Probabilities))
			legend := make(map[string]string, len(answer.Probabilities))
			for _, probability := range answer.Probabilities {
				var key string
				if answer.Type == "score" {
					var index int
					if common.Unmarshal(probability.Value, &index) != nil || index < 0 || index >= len(question.Levels) {
						return nil, errors.New("invalid decision score level")
					}
					key = strconv.Itoa(index)
					legend[key] = question.Levels[index].Label
				} else if common.Unmarshal(probability.Value, &key) != nil || !slices.ContainsFunc(question.Choices, func(item decisionChoice) bool { return item.Value == key }) {
					return nil, errors.New("invalid decision choice value")
				}
				if _, duplicate := probabilities[key]; duplicate {
					return nil, errors.New("duplicate decision probability")
				}
				if probability.Probability < 0 || probability.Probability > 1 {
					return nil, errors.New("invalid decision probability")
				}
				probabilities[key] = probability.Probability
			}
			result["probabilities"] = probabilities
			if answer.Type == "score" {
				if answer.Score == nil || *answer.Score < 0 || *answer.Score > float64(len(question.Levels)-1) {
					return nil, errors.New("invalid decision score")
				}
				result["score"], result["legend"] = *answer.Score, legend
			} else {
				var choice string
				if common.Unmarshal(answer.Choice, &choice) != nil || !slices.ContainsFunc(question.Choices, func(item decisionChoice) bool { return item.Value == choice }) {
					return nil, errors.New("invalid decision choice")
				}
				result["choice"] = choice
			}
		}
		answers[answer.Name] = result
	}
	result := map[string]any{"answers": answers, "usage": map[string]int{
		"total_input_tokens": usage.PromptTokens, "total_output_tokens": usage.CompletionTokens, "total_tokens": usage.TotalTokens,
	}}
	if blocked > 0 {
		// The Gemini wire format expresses refusals for the entire request,
		// not per answer. Do not return a partial map as if it were complete.
		delete(result, "answers")
		result["prompt_feedback"] = map[string]string{"block_reason": "OTHER"}
	}
	return common.Marshal(result)
}
