package main

import (
	"crypto/rand"
	"sync"
)

// protoKind is the upstream wire protocol a profile serves.
type protoKind string

const (
	protoMessages     protoKind = "messages"
	protoResponses    protoKind = "responses"
	protoGemini       protoKind = "gemini"
	protoInteractions protoKind = "interactions"
	protoChat         protoKind = "chat"
)

// maxRequestBody bounds one recorded upstream request. Real agent traffic
// (full conversation histories) fits comfortably; a runaway body is refused
// rather than exhausting the simulator.
const maxRequestBody = 64 << 20

// requestRecord is exactly what arrived on the wire, retained per profile.
type requestRecord struct {
	Index      int               `json:"index"`
	Method     string            `json:"method"`
	Path       string            `json:"path"`
	Query      string            `json:"query,omitempty"`
	Headers    map[string]string `json:"headers"`
	BodyBase64 string            `json:"bodyBase64"`
	Verdict    string            `json:"verdict"`
	Rejection  string            `json:"rejection,omitempty"`
}

// eventRecord tracks the lifecycle of one streamed upstream response.
type eventRecord struct {
	Index            int  `json:"index"`
	HeldAtChunk      int  `json:"heldAtChunk,omitempty"`
	UpstreamCanceled bool `json:"upstreamCanceled"`
	Completed        bool `json:"completed"`
}

// heldStream is one stream parked after a scripted chunk count.
type heldStream struct {
	release   chan struct{}
	released  bool
	requestID int
}

// profileState is the independent state of one mounted profile.
type profileState struct {
	name string
	id   byte

	mu       sync.Mutex
	turns    []turn
	requests []requestRecord
	events   map[int]*eventRecord
	held     *heldStream
	conv     conversationState

	// handle renders this profile's upstream responses.
	handle func(*exchange)
}

// conversationState remembers what a profile issued so replayed artifacts can
// be verified the way a vendor verifies them.
type conversationState struct {
	// issued maps a binding key to the signature the simulator issued for it.
	issued map[string]string
	// lastThinkingTurn tracks the unbroken-run rule per conversation digest.
	lastThinkingTurn map[string]int
	// pairs records the output items that immediately followed a reasoning
	// item, and pairOwners the reverse relation.
	pairs      map[string][]string
	pairOwners map[string]string
	// reasoningPrefixes records the input prefix digest at issue time.
	reasoningPrefixes map[string][32]byte
	// safetyIDs records the safety identifier seen per conversation.
	safetyIDs map[string]string
	// configUpdates records configuration_update input items seen.
	configUpdates []string
	// continuationRequest is the canonical original Gemini request and
	// continuationHop the hop currently being served.
	continuationRequest []byte
	continuationHop     int
	// apiKey is the most recent x-goog-api-key seen.
	apiKey string
	// chatReasoning records reasoning text a chat profile issued.
	chatReasoning []string
}

func newProfileState(name string, id byte) *profileState {
	return &profileState{
		name:   name,
		id:     id,
		events: make(map[int]*eventRecord),
		conv:   newConversationState(),
	}
}

func newConversationState() conversationState {
	return conversationState{
		issued:            make(map[string]string),
		lastThinkingTurn:  make(map[string]int),
		pairs:             make(map[string][]string),
		pairOwners:        make(map[string]string),
		reasoningPrefixes: make(map[string][32]byte),
		safetyIDs:         make(map[string]string),
	}
}

// simulator is the whole process state.
type simulator struct {
	simKey   [32]byte
	profiles map[string]*profileState
}

func newSimulator() *simulator {
	s := &simulator{profiles: make(map[string]*profileState)}
	if _, err := rand.Read(s.simKey[:]); err != nil {
		panic("mockupstream: cannot read the signature key: " + err.Error())
	}
	for i := range profiles {
		entry := &profiles[i]
		state := newProfileState(entry.name, byte(i+1))
		state.handle = entry.handle
		s.profiles[entry.name] = state
	}
	return s
}

func (s *simulator) profile(name string) *profileState {
	return s.profiles[name]
}

// reset clears every profile's scripted turns, recorded requests, events and
// held streams.
func (s *simulator) reset() {
	for _, p := range s.profiles {
		p.mu.Lock()
		p.turns = nil
		p.requests = nil
		p.events = make(map[int]*eventRecord)
		if p.held != nil {
			p.releaseHeldLocked()
		}
		p.held = nil
		p.conv = newConversationState()
		p.mu.Unlock()
	}
}

// recordRequest appends one request record and returns its index.
func (p *profileState) recordRequest(rec requestRecord) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	rec.Index = len(p.requests) + 1
	rec.Verdict = "accepted"
	p.requests = append(p.requests, rec)
	p.events[rec.Index] = &eventRecord{Index: rec.Index}
	return rec.Index
}

// finishRequest records the verdict of a request.
func (p *profileState) finishRequest(index int, rejection string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.requests {
		if p.requests[i].Index != index {
			continue
		}
		if rejection == "" {
			p.requests[i].Verdict = "accepted"
			p.requests[i].Rejection = ""
		} else {
			p.requests[i].Verdict = "rejected"
			p.requests[i].Rejection = rejection
		}
		return
	}
}

// nextTurn consumes one scripted turn; an exhausted script answers a
// deterministic default text turn.
func (p *profileState) nextTurn() turn {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.turns) > 0 {
		t := p.turns[0]
		if t.ContinuationHops > 0 {
			// A scripted continuation keeps the turn at the head until its
			// hops are spent; the final answer is the next request.
			t.ContinuationHops--
			t.continuationHop = true
			p.turns[0] = t
			return t
		}
		p.turns = p.turns[1:]
		return t
	}
	return defaultTurn()
}

func (p *profileState) scriptTurns(turns []turn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.turns = append(p.turns, turns...)
}

// markHeld parks the request's stream after the given chunk count.
func (p *profileState) markHeld(requestID, chunk int) *heldStream {
	p.mu.Lock()
	defer p.mu.Unlock()
	h := &heldStream{release: make(chan struct{}), requestID: requestID}
	p.held = h
	if ev := p.events[requestID]; ev != nil {
		ev.HeldAtChunk = chunk
	}
	return h
}

func (h *heldStream) wait(done <-chan struct{}) (canceled bool) {
	select {
	case <-h.release:
		return false
	case <-done:
		return true
	}
}

func (p *profileState) releaseHeldLocked() {
	if p.held != nil && !p.held.released {
		p.held.released = true
		close(p.held.release)
	}
}

func (p *profileState) releaseHeld() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.releaseHeldLocked()
}

// finishHeld ends a hold from the handler side: a client cancel releases the
// parked stream too, so /control/held stops reporting it.
func (p *profileState) finishHeld(h *heldStream) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !h.released {
		h.released = true
		close(h.release)
	}
}

// recordIssued remembers an artifact the profile issued, keyed by its binding,
// so a later replay can distinguish a moved block (prefix mismatch) from a
// signature that was never issued (foreign conversation).
func (p *profileState) recordIssued(binding []byte, sig string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.conv.issued[string(binding)] = sig
}

// issuedSignature returns the artifact previously issued for a binding.
func (p *profileState) issuedSignature(binding []byte) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	sig, ok := p.conv.issued[string(binding)]
	return sig, ok
}

// signatureIssuedAnywhere reports whether any binding ever carried this exact
// artifact, which separates "replayed at the wrong place" from "never ours".
func (p *profileState) signatureIssuedAnywhere(sig string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, issued := range p.conv.issued {
		if issued == sig {
			return true
		}
	}
	return false
}

// recordPair remembers which output items followed a reasoning item.
func (p *profileState) recordPair(reasoningID string, following []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.conv.pairs[reasoningID] = append([]string(nil), following...)
	for _, id := range following {
		p.conv.pairOwners[id] = reasoningID
	}
}

func (p *profileState) pairedItems(reasoningID string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.conv.pairs[reasoningID]...)
}

func (p *profileState) pairedOwner(itemID string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	owner, ok := p.conv.pairOwners[itemID]
	return owner, ok
}

func (p *profileState) recordReasoningPrefix(reasoningID string, prefix [32]byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.conv.reasoningPrefixes[reasoningID] = prefix
}

func (p *profileState) reasoningPrefix(reasoningID string) ([32]byte, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	prefix, ok := p.conv.reasoningPrefixes[reasoningID]
	return prefix, ok
}

func (p *profileState) safetyIdentifier(conversation string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	value, ok := p.conv.safetyIDs[conversation]
	return value, ok
}

func (p *profileState) recordSafetyIdentifier(conversation, value string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.conv.safetyIDs[conversation] = value
}

func (p *profileState) recordConfigurationUpdate(raw string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.conv.configUpdates = append(p.conv.configUpdates, raw)
}

// requestRejected reports whether the recorded request was refused.
func (p *profileState) requestRejected(index int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.requests {
		if p.requests[i].Index == index {
			return p.requests[i].Verdict == "rejected"
		}
	}
	return false
}

// continuation returns the canonical original continuation request and hop.
func (p *profileState) continuation() ([]byte, int, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conv.continuationRequest == nil {
		return nil, 0, false
	}
	return append([]byte(nil), p.conv.continuationRequest...), p.conv.continuationHop, true
}

func (p *profileState) recordContinuation(original []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.conv.continuationRequest = append([]byte(nil), original...)
	p.conv.continuationHop = 0
}

func (p *profileState) setContinuationHop(hop int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.conv.continuationHop = hop
}

func (p *profileState) recordAPIKey(key string) (previous string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	previous = p.conv.apiKey
	p.conv.apiKey = key
	return previous
}

func (p *profileState) previousAPIKey() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.conv.apiKey
}

func (p *profileState) recordReasoningIssued(text string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.conv.chatReasoning = append(p.conv.chatReasoning, text)
}

func (p *profileState) reasoningIssued(text string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, issued := range p.conv.chatReasoning {
		if issued == text {
			return true
		}
	}
	return false
}

func (p *profileState) isHeld() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.held != nil && !p.held.released
}

func (p *profileState) markCanceled(requestID int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if ev := p.events[requestID]; ev != nil {
		ev.UpstreamCanceled = true
	}
}

func (p *profileState) markCompleted(requestID int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if ev := p.events[requestID]; ev != nil {
		ev.Completed = true
	}
}

func (p *profileState) snapshotRequests() []requestRecord {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]requestRecord, len(p.requests))
	copy(out, p.requests)
	return out
}

func (p *profileState) snapshotEvents() []eventRecord {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]eventRecord, 0, len(p.events))
	for i := 1; i <= len(p.requests); i++ {
		if ev := p.events[i]; ev != nil {
			out = append(out, *ev)
		}
	}
	return out
}
