package transcode

import "encoding/json"

func responsesReasoningDone(frame SSEEvent) bool {
	var event struct {
		Type string `json:"type"`
		Item struct {
			Type             string `json:"type"`
			EncryptedContent string `json:"encrypted_content"`
		} `json:"item"`
	}
	return json.Unmarshal(frame.Data, &event) == nil &&
		event.Type == "response.output_item.done" && event.Item.Type == "reasoning" &&
		event.Item.EncryptedContent != ""
}

func responsesFollowingItemID(frame SSEEvent) string {
	var event struct {
		Type string `json:"type"`
		Item struct {
			Type string `json:"type"`
			ID   string `json:"id"`
		} `json:"item"`
	}
	if json.Unmarshal(frame.Data, &event) != nil || event.Type != "response.output_item.added" ||
		event.Item.Type == "reasoning" {
		return ""
	}
	return event.Item.ID
}
