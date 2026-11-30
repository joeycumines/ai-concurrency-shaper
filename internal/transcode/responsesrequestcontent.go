package transcode

import (
	"errors"
	"fmt"
)

// canonicalTurnPartsToEasyMessage renders canonical content parts into a
// Responses easy input message.
func canonicalTurnPartsToEasyMessage(
	role CanonicalRole,
	parts []CanonicalPart,
) (*ResponsesEasyInputMessage, error) {
	message := &ResponsesEasyInputMessage{
		Role: responsesInputRoleFromCanonical(role),
	}
	content, err := canonicalPartsToResponsesContent(role, parts)
	if err != nil {
		return nil, err
	}
	message.Content = content
	return message, nil
}

// responsesInputRoleFromCanonical maps a canonical role to a Responses input
// role.
func responsesInputRoleFromCanonical(role CanonicalRole) ResponsesInputRole {
	switch role {
	case CanonicalAssistant:
		return ResponsesInputRoleAssistant
	case CanonicalSystem:
		return ResponsesInputRoleSystem
	case CanonicalDeveloper:
		return ResponsesInputRoleDeveloper
	default:
		return ResponsesInputRoleUser
	}
}

// canonicalPartsToResponsesContent renders canonical content parts into the
// Responses message content union. The union depends on the role: the endpoint
// refuses anything but output_text and refusal under an assistant message
// ("Supported values are: 'output_text' and 'refusal'."), although the
// published schema also allows input parts there.
func canonicalPartsToResponsesContent(
	role CanonicalRole,
	parts []CanonicalPart,
) (ResponsesInputMessageContent, error) {
	var wireParts []ResponsesInputContentPart
	for i, part := range parts {
		switch value := part.(type) {
		case CanonicalText:
			if role == CanonicalAssistant {
				wireParts = append(wireParts, &ResponsesOutputText{
					Type:        "output_text",
					Text:        value.Text,
					Annotations: []ResponsesAnnotation{},
				})
				continue
			}
			wireParts = append(wireParts, &ResponsesInputText{
				Type: "input_text",
				Text: value.Text,
			})

		case CanonicalImage:
			if role == CanonicalAssistant {
				return ResponsesInputMessageContent{}, &UnsupportedFeatureError{
					Protocol: "responses",
					Path:     "input[].content",
					Feature:  "image in an assistant message",
				}
			}
			image, err := canonicalImageToResponsesInputImage(value)
			if err != nil {
				return ResponsesInputMessageContent{}, fmt.Errorf(
					"content part %d: %w",
					i,
					err,
				)
			}
			wireParts = append(wireParts, image)

		case CanonicalDocument:
			if role == CanonicalAssistant {
				return ResponsesInputMessageContent{}, &UnsupportedFeatureError{
					Protocol: "responses",
					Path:     "input[].content",
					Feature:  "document in an assistant message",
				}
			}
			file, err := canonicalDocumentToResponsesInputFile(value)
			if err != nil {
				return ResponsesInputMessageContent{}, fmt.Errorf(
					"content part %d: %w",
					i,
					err,
				)
			}
			wireParts = append(wireParts, file)

		case CanonicalRefusal:
			if role == CanonicalAssistant {
				wireParts = append(wireParts, &ResponsesOutputRefusal{Type: "refusal", Refusal: value.Text})
				continue
			}
			return ResponsesInputMessageContent{}, &UnsupportedFeatureError{
				Protocol: "responses",
				Path:     "input[].content",
				Feature:  "refusal input content",
			}

		case CanonicalFunctionCall, CanonicalFunctionResult:
			return ResponsesInputMessageContent{}, errors.New(
				"function calls and results must be rendered as separate input items",
			)

		case CanonicalThinkingPart:
			// Marker-signature thinking is proxy-synthesized reasoning: the
			// request path scrubs it from replayed history before upstream
			// rendering, so it never reaches a Responses upstream. Any other
			// signature was refused by ValidateCanonicalRequest, which is the
			// only gate that inspects turn parts (the artifact gate covers
			// request.Artifacts).
			continue

		default:
			return ResponsesInputMessageContent{}, fmt.Errorf(
				"content part %d: unknown canonical part %T",
				i,
				part,
			)
		}
	}
	return ResponsesInputMessageContent{Parts: wireParts}, nil
}

// canonicalImageToResponsesInputImage renders a canonical image into an
// input_image content part, using image_url with a base64 data URL when the
// image is inline. Detail defaults to auto (the API default) when the source
// dialect did not specify one.
func canonicalImageToResponsesInputImage(
	image CanonicalImage,
) (*ResponsesInputImage, error) {
	detail := image.Detail
	if detail == "" {
		detail = "auto"
	}
	if image.URL != "" {
		return &ResponsesInputImage{
			Type:     "input_image",
			Detail:   detail,
			ImageURL: image.URL,
		}, nil
	}
	if image.Base64 != "" {
		url, err := imageDataURL(image.MediaType, image.Base64)
		if err != nil {
			return nil, err
		}
		return &ResponsesInputImage{
			Type:     "input_image",
			Detail:   detail,
			ImageURL: url,
		}, nil
	}
	return nil, errors.New("canonical image has neither URL nor base64 data")
}

// imageDataURL builds a base64 data URL for an image media type.
// encodeDataURL builds a data URL for any media type (documents included).
func encodeDataURL(mediaType, base64Data string) (string, error) {
	if base64Data == "" {
		return "", errors.New("empty data")
	}
	return "data:" + mediaType + ";base64," + base64Data, nil
}

func imageDataURL(mediaType, base64Data string) (string, error) {
	switch mediaType {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
	default:
		return "", fmt.Errorf("unsupported image media type %q", mediaType)
	}
	if base64Data == "" {
		return "", errors.New("empty image data")
	}
	return "data:" + mediaType + ";base64," + base64Data, nil
}

// canonicalDocumentToResponsesInputFile renders a canonical document into an
// input_file content part.
func canonicalDocumentToResponsesInputFile(
	document CanonicalDocument,
) (*ResponsesInputFile, error) {
	file := &ResponsesInputFile{
		Type:     "input_file",
		FileID:   document.FileID,
		FileURL:  document.URL,
		Filename: document.Filename,
	}
	if document.Base64 != "" {
		file.FileData = document.Base64
		if document.MediaType != "" {
			var err error
			if file.FileData, err = encodeDataURL(document.MediaType, document.Base64); err != nil {
				return nil, err
			}
		}
	}
	if err := file.Validate(); err != nil {
		return nil, err
	}
	return file, nil
}

// canonicalPartsToFunctionOutput renders canonical parts into a Responses
// function_call_output output union.
func canonicalPartsToFunctionOutput(
	parts []CanonicalPart,
) (ResponsesFunctionOutput, error) {
	// A single text part renders as the string arm; anything richer renders
	// as a part array.
	if len(parts) == 1 {
		if text, ok := parts[0].(CanonicalText); ok {
			return ResponsesFunctionOutput{Text: &text.Text}, nil
		}
	}
	content, err := canonicalPartsToResponsesContent(CanonicalUser, parts)
	if err != nil {
		return ResponsesFunctionOutput{}, err
	}
	return ResponsesFunctionOutput{Parts: content.Parts}, nil
}
