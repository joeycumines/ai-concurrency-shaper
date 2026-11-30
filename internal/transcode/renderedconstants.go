package transcode

// RenderedRequestConstants enumerates every proxy-supplied string value that a
// request renderer is permitted to emit without the client having sent it.
// Values outside this table (for example an invented empty tool description or
// an unannounced filler string) indicate an unmodeled synthesis defect.
var RenderedRequestConstants = map[string]string{
	// Structural role and type discriminators across Chat, Responses, Messages, Gemini.
	"system":               "wire role discriminator",
	"developer":            "wire role discriminator",
	"user":                 "wire role discriminator",
	"assistant":            "wire role discriminator",
	"tool":                 "wire role discriminator",
	"model":                "Gemini wire role discriminator",
	"function":             "tool / tool_choice type discriminator",
	"message":              "Responses input item type discriminator",
	"text":                 "content block type discriminator",
	"input_text":           "Responses user/system content part type discriminator",
	"output_text":          "Responses assistant content part type discriminator",
	"refusal":              "Responses assistant refusal part type discriminator",
	"input_image":          "Responses image part type discriminator",
	"input_file":           "Responses document part type discriminator",
	"image":                "Messages image block type discriminator",
	"document":             "Messages document block type discriminator",
	"image_url":            "Chat image block type discriminator",
	"base64":               "Messages inline source type discriminator",
	"url":                  "Messages URL source type discriminator",
	"file":                 "Messages file source type discriminator",
	"function_call":        "Responses function call item type discriminator",
	"function_call_output": "Responses function call output item type discriminator",
	"tool_use":             "Messages tool_use block type discriminator",
	"tool_result":          "Messages tool_result block type discriminator",
	"custom":               "Messages custom tool type discriminator",
	"object":               "JSON schema default root type",

	// Tool choice and response format discriminators.
	"auto":        "default tool_choice / image detail mode",
	"none":        "tool_choice none mode",
	"any":         "Messages tool_choice any mode",
	"required":    "Chat/Responses tool_choice required mode",
	"ANY":         "Gemini functionCallingConfig ANY mode",
	"AUTO":        "Gemini functionCallingConfig AUTO mode",
	"NONE":        "Gemini functionCallingConfig NONE mode",
	"high":        "Chat image detail fallback for Responses 'original'",
	"low":         "image detail mode",
	"json_schema": "Chat/Responses structured output format type",
	"json_object": "Chat structured output format type",
	"application/json": "Gemini responseMimeType for structured output",

	// Sanctioned proxy-synthesized markers (each paired with a Note or Loss).
	"{}":                               "empty JSON object for zero-argument tool calls",
	"[tool_result_error]":              "Chat/Responses tool_result_error_status prefix",
	"[content not forwarded]":          "Gemini non-portable tool_result_multimodal_content marker",
	"skip_thought_signature_validator": "Gemini documented thought-signature placeholder (gemini_thought_signature_placeholder)",
	"completed":                        "Responses item status discriminator",
	"ephemeral":                        "Anthropic cache_control type",
}
