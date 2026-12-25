package transcode

import "encoding/json"

// pairedItemID is the upstream id of an output item that followed a reasoning
// item, with the type of the item it names. The type decides which replayed
// item may carry the id; the spelling of an id is opaque.
type pairedItemID struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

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

func responsesFollowingItemID(frame SSEEvent) pairedItemID {
	var event struct {
		Type string `json:"type"`
		Item struct {
			Type string `json:"type"`
			ID   string `json:"id"`
		} `json:"item"`
	}
	if json.Unmarshal(frame.Data, &event) != nil || event.Type != "response.output_item.added" ||
		event.Item.Type == "reasoning" {
		return pairedItemID{}
	}
	return pairedItemID{Type: event.Item.Type, ID: event.Item.ID}
}
