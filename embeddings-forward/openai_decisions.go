package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// openAIPart is one text or image part of an OpenAI Decisions message or
// question instruction.
type openAIPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
}

type openAIChoice struct {
	Value       string `json:"value"`
	Description string `json:"description,omitempty"`
}

type openAILevel struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type openAIQuestion struct {
	Type         string         `json:"type"`
	Name         string         `json:"name"`
	Instructions any            `json:"instructions"`
	Choices      []openAIChoice `json:"choices,omitempty"`
	Levels       []openAILevel  `json:"levels,omitempty"`
}

type typedQuestion struct {
	Type         string          `json:"type"`
	Instructions json.RawMessage `json:"instructions"`
	Criteria     json.RawMessage `json:"criteria"`
}

type namedImage struct {
	key string
	url string
}

// openAIDecisionBody translates a System One or Decisions request for OpenAI's
// /v1/decisions. OpenAI rejects unknown fields, so only the model, state,
// questions and assets are carried over. An error means OpenAI cannot express
// the request; another provider may.
func openAIDecisionBody(top map[string]json.RawMessage, m match, batch []field) ([]byte, error) {
	state := top["state"]
	images, err := decisionImages(top["assets"])
	if err != nil {
		return nil, err
	}
	var stateImages, questionImages []namedImage
	for _, image := range images {
		// Images referenced only by questions travel with those questions.
		if !bytes.Contains(state, []byte(image.key)) && bytes.Contains(top["questions"], []byte(image.key)) {
			questionImages = append(questionImages, image)
		} else {
			stateImages = append(stateImages, image)
		}
	}
	input := openAIContent(guidanceText(state), stateImages)
	if len(stateImages) > 0 {
		input = []map[string]any{{"role": "user", "content": input}}
	}
	questions := make([]openAIQuestion, len(batch))
	for i, q := range batch {
		if questions[i], err = toOpenAIQuestion(q, questionImages); err != nil {
			return nil, err
		}
	}
	return mustJSON(map[string]any{"model": m.mapping.Name, "input": input, "questions": questions}), nil
}

func decisionImages(assets json.RawMessage) ([]namedImage, error) {
	if len(assets) == 0 || string(assets) == "null" {
		return nil, nil
	}
	fields, err := orderedObject(assets)
	if err != nil {
		return nil, fmt.Errorf("assets must be a JSON object")
	}
	images := make([]namedImage, 0, len(fields))
	for _, f := range fields {
		var asset struct {
			Format string `json:"format"`
			Data   string `json:"data_base64"`
		}
		if json.Unmarshal(f.value, &asset) != nil || asset.Data == "" {
			return nil, fmt.Errorf("asset %q has no data_base64 image", f.key)
		}
		format := asset.Format
		if format == "jpg" {
			format = "jpeg"
		}
		images = append(images, namedImage{key: f.key, url: "data:image/" + format + ";base64," + asset.Data})
	}
	return images, nil
}

// openAIContent returns plain text, or text followed by labelled images so
// references to an asset key in the text stay meaningful.
func openAIContent(text string, images []namedImage) any {
	if len(images) == 0 {
		return text
	}
	var parts []openAIPart
	if text != "" {
		parts = append(parts, openAIPart{Type: "input_text", Text: text})
	}
	for _, image := range images {
		parts = append(parts,
			openAIPart{Type: "input_text", Text: "Image " + image.key + ":"},
			openAIPart{Type: "input_image", ImageURL: image.url})
	}
	return parts
}

func toOpenAIQuestion(q field, images []namedImage) (openAIQuestion, error) {
	var question typedQuestion
	if err := json.Unmarshal(q.value, &question); err != nil {
		return openAIQuestion{}, fmt.Errorf("question %q is not a valid question object", q.key)
	}
	out := openAIQuestion{Name: q.key}
	text := guidanceText(question.Instructions)
	switch question.Type {
	case "noul":
		out.Type = "predicate"
		var criteria struct {
			True  json.RawMessage `json:"true"`
			False json.RawMessage `json:"false"`
		}
		if len(question.Criteria) > 0 && json.Unmarshal(question.Criteria, &criteria) != nil {
			return openAIQuestion{}, fmt.Errorf("question %q: noul criteria must be an object", q.key)
		}
		// Predicates have no criteria field, so the guidance joins the instructions.
		if value := guidanceText(criteria.True); value != "" {
			text += "\nTrue: " + value
		}
		if value := guidanceText(criteria.False); value != "" {
			text += "\nFalse: " + value
		}
		text = strings.TrimPrefix(text, "\n")
	case "choice":
		out.Type = "choice"
		criteria, err := orderedObject(question.Criteria)
		if err != nil {
			return openAIQuestion{}, fmt.Errorf("question %q: choice criteria must be an object", q.key)
		}
		for _, c := range criteria {
			out.Choices = append(out.Choices, openAIChoice{Value: c.key, Description: guidanceText(c.value)})
		}
	case "score":
		out.Type = "score"
		criteria, err := scoreCriteria(question.Criteria)
		if err != nil {
			return openAIQuestion{}, fmt.Errorf("question %q: score criteria must be an array", q.key)
		}
		for i, c := range criteria {
			out.Levels = append(out.Levels, openAILevel{Label: strconv.Itoa(i), Description: guidanceText(c)})
		}
	default:
		return openAIQuestion{}, fmt.Errorf("question %q: type %q is not supported by OpenAI Decisions", q.key, question.Type)
	}
	var referenced []namedImage
	for _, image := range images {
		if bytes.Contains(q.value, []byte(image.key)) {
			referenced = append(referenced, image)
		}
	}
	out.Instructions = openAIContent(text, referenced)
	return out, nil
}

func scoreCriteria(raw json.RawMessage) ([]json.RawMessage, error) {
	var criteria []json.RawMessage
	err := json.Unmarshal(raw, &criteria)
	return criteria, err
}

// guidanceText returns a JSON string's value, "" for null or absent, and
// compact JSON for structured values.
func guidanceText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var compact bytes.Buffer
	if json.Compact(&compact, raw) != nil {
		return string(raw)
	}
	return compact.String()
}

// fromOpenAIDecision rewrites OpenAI's answer array as the keyed answers both
// client routes return. A body it cannot read is returned unchanged, which
// parseAnswers then rejects as malformed.
func fromOpenAIDecision(body []byte, batch []field) []byte {
	var top map[string]json.RawMessage
	var answers []struct {
		Type          string          `json:"type"`
		Name          string          `json:"name"`
		Probability   json.RawMessage `json:"probability"`
		Choice        json.RawMessage `json:"choice"`
		Score         json.RawMessage `json:"score"`
		Confidence    json.RawMessage `json:"confidence"`
		Probabilities []struct {
			Value       json.RawMessage `json:"value"`
			Probability json.RawMessage `json:"probability"`
		} `json:"probabilities"`
	}
	if json.Unmarshal(body, &top) != nil || json.Unmarshal(top["answers"], &answers) != nil {
		return body
	}
	questions := make(map[string]json.RawMessage, len(batch))
	for _, q := range batch {
		questions[q.key] = q.value
	}
	keyed := make([]field, 0, len(answers))
	for _, a := range answers {
		var out []field
		add := func(key string, value json.RawMessage) {
			if len(value) > 0 {
				out = append(out, field{key: key, value: value})
			}
		}
		probabilities := make([]field, len(a.Probabilities))
		for i, p := range a.Probabilities {
			probabilities[i] = field{key: guidanceText(p.Value), value: p.Probability}
		}
		switch a.Type {
		case "predicate":
			add("type", mustJSON("noul"))
			add("noul", a.Probability)
		case "choice":
			add("type", mustJSON("choice"))
			add("choice", a.Choice)
			add("confidence", a.Confidence)
			add("probabilities", encodeObject(probabilities))
		case "score":
			add("type", mustJSON("score"))
			add("score", a.Score)
			add("confidence", a.Confidence)
			var question typedQuestion
			_ = json.Unmarshal(questions[a.Name], &question)
			criteria, _ := scoreCriteria(question.Criteria)
			legend := make([]field, len(criteria))
			for i, c := range criteria {
				legend[i] = field{key: strconv.Itoa(i), value: c}
			}
			add("legend", encodeObject(legend))
			add("probabilities", encodeObject(probabilities))
		default:
			add("type", mustJSON(a.Type))
		}
		keyed = append(keyed, field{key: a.Name, value: encodeObject(out)})
	}
	top["answers"] = encodeObject(keyed)
	return mustJSON(top)
}
