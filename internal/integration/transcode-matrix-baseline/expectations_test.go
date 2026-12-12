package integration

import (
	"strings"
	"testing"
)

// scenario is one matrix scenario.
type scenario string

const (
	S1 scenario = "S1" // single-turn text
	S2 scenario = "S2" // 3-turn tool loop
	S3 scenario = "S3" // reasoning replay across 3 turns
	S4 scenario = "S4" // mid-stream client cancel
	S5 scenario = "S5" // post-queue-comments tampered-envelope refusal
	S6 scenario = "S6" // upstream 429/503 relay
	S7 scenario = "S7" // envelope hygiene (assertion, not an expectation)
)

// outcome is the pinned CURRENT behaviour of one cell.
type outcome struct {
	status     int  // expected HTTP status
	errorEvent bool // the client stream carried a dialect error terminal
	noCarrier  bool // the carrier turn delivered no re-embeddable reasoning carrier
	// carrierStatus/carrierErrorEvent pin a failed carrier turn (S5's first
	// request).
	carrierStatus     int
	carrierErrorEvent bool
	// identityLost pins that the tool call/result identity was lost on the
	// upstream replay (S2).
	identityLost bool
}

// accepts reports whether an observed outcome matches the pin.
func (o outcome) accepts(observed outcome) bool {
	return o.status == observed.status && o.errorEvent == observed.errorEvent && o.identityLost == observed.identityLost
}

// expectationKey identifies one pinned cell.
type expectationKey struct {
	scenario scenario
	cell     string
	profile  string
	stream   bool
}

func cellKey(cell matrixCell) string {
	return string(cell.client) + "->" + string(cell.upstream)
}

// expectationOverrides pins cells whose current behaviour differs from the
// scenario default. It is filled from observed runs and reviewed cell by cell;
// later milestones flip exactly the cells their product change fixes.
var expectationOverrides = map[expectationKey]outcome{
	{scenario: S5, cell: "messages->messages", profile: "anthropic-fable-strict@main", stream: true}:             {status: 400},
	{scenario: S5, cell: "messages->messages", profile: "anthropic-oss-unsigned@carrier", stream: false}:         {noCarrier: true},
	{scenario: S5, cell: "messages->messages", profile: "anthropic-oss-unsigned@carrier", stream: true}:          {noCarrier: true},
	{scenario: S3, cell: "messages->responses", profile: "responses-openai-gpt62-strict@t2", stream: false}:      {status: 400},
	{scenario: S3, cell: "messages->responses", profile: "responses-openai-gpt62-strict@t2", stream: true}:       {status: 400},
	{scenario: S5, cell: "messages->responses", profile: "responses-openai-gpt62-strict@main", stream: true}:     {status: 400},
	{scenario: S3, cell: "messages->responses", profile: "responses-azure-stateless@t2", stream: false}:          {status: 400},
	{scenario: S3, cell: "messages->responses", profile: "responses-azure-stateless@t2", stream: true}:           {status: 400},
	{scenario: S5, cell: "messages->responses", profile: "responses-azure-stateless@main", stream: true}:         {status: 400},
	{scenario: S5, cell: "messages->responses", profile: "responses-meta-include-required@main", stream: false}:  {status: 200},
	{scenario: S5, cell: "messages->responses", profile: "responses-meta-include-required@main", stream: true}:   {status: 200},
	{scenario: S5, cell: "messages->gemini", profile: "gemini-gc-strict-v4@main", stream: false}:                 {status: 200},
	{scenario: S5, cell: "messages->gemini", profile: "gemini-gc-strict-v4@main", stream: true}:                  {status: 400},
	{scenario: S2, cell: "messages->interactions", profile: "gemini-interactions-cloud@t1", stream: false}:       {status: 502},
	{scenario: S5, cell: "messages->interactions", profile: "gemini-interactions-cloud@main", stream: false}:     {status: 200},
	{scenario: S2, cell: "messages->interactions", profile: "gemini-interactions-cloud@t1", stream: true}:        {status: 200, errorEvent: true},
	{scenario: S3, cell: "messages->interactions", profile: "gemini-interactions-cloud@t1", stream: true}:        {status: 200, errorEvent: true},
	{scenario: S5, cell: "messages->interactions", profile: "gemini-interactions-developer@main", stream: false}: {status: 200},
	{scenario: S3, cell: "messages->interactions", profile: "gemini-interactions-developer@t1", stream: true}:    {status: 200, errorEvent: true},
	{scenario: S2, cell: "messages->chat", profile: "chat-deepseek-kimi-strict@t2", stream: false}:               {status: 400},
	{scenario: S5, cell: "messages->chat", profile: "chat-deepseek-kimi-strict@main", stream: false}:             {status: 200},
	{scenario: S2, cell: "messages->chat", profile: "chat-deepseek-kimi-strict@t2", stream: true}:                {status: 400},
	{scenario: S5, cell: "messages->chat", profile: "chat-deepseek-kimi-strict@main", stream: true}:              {status: 200},
	{scenario: S5, cell: "messages->chat", profile: "chat-vllm-modern@main", stream: false}:                      {status: 200},
	{scenario: S5, cell: "messages->chat", profile: "chat-vllm-modern@main", stream: true}:                       {status: 200},
	{scenario: S5, cell: "messages->chat", profile: "chat-llamacpp-quirks@main", stream: false}:                  {status: 200},
	{scenario: S5, cell: "messages->chat", profile: "chat-llamacpp-quirks@main", stream: true}:                   {status: 200},
	{scenario: S2, cell: "messages->chat", profile: "chat-gemini-openai-compat@t2", stream: false}:               {status: 400},
	{scenario: S5, cell: "messages->chat", profile: "chat-gemini-openai-compat@carrier", stream: false}:          {noCarrier: true},
	{scenario: S2, cell: "messages->chat", profile: "chat-gemini-openai-compat@t2", stream: true}:                {status: 400},
	{scenario: S5, cell: "messages->chat", profile: "chat-gemini-openai-compat@carrier", stream: true}:           {noCarrier: true},
	{scenario: S5, cell: "messages->chat", profile: "chat-openrouter-details@main", stream: false}:               {status: 200},
	{scenario: S5, cell: "messages->chat", profile: "chat-openrouter-details@main", stream: true}:                {status: 200},
	{scenario: S5, cell: "messages->chat", profile: "chat-strict-openai-groq@carrier", stream: false}:            {noCarrier: true},
	{scenario: S5, cell: "messages->chat", profile: "chat-strict-openai-groq@carrier", stream: true}:             {noCarrier: true},
	{scenario: S3, cell: "responses->messages", profile: "anthropic-fable-strict@t3", stream: false}:             {status: 400},
	{scenario: S3, cell: "responses->messages", profile: "anthropic-fable-strict@t1", stream: true}:              {status: 200, errorEvent: true},
	{scenario: S3, cell: "responses->messages", profile: "anthropic-cohort-warn@t3", stream: false}:              {status: 400},
	{scenario: S3, cell: "responses->messages", profile: "anthropic-cohort-warn@t1", stream: true}:               {status: 200, errorEvent: true},
	{scenario: S3, cell: "responses->messages", profile: "anthropic-oss-unsigned@t1", stream: false}:             {status: 502},
	{scenario: S3, cell: "responses->messages", profile: "anthropic-oss-unsigned@t1", stream: true}:              {status: 200, errorEvent: true},
	{scenario: S5, cell: "responses->responses", profile: "responses-openai-gpt62-strict@main", stream: true}:    {status: 400},
	{scenario: S5, cell: "responses->gemini", profile: "gemini-gc-strict-v4@main", stream: true}:                 {status: 400},
	{scenario: S2, cell: "responses->interactions", profile: "gemini-interactions-cloud@t1", stream: false}:      {status: 502},
	{scenario: S2, cell: "responses->interactions", profile: "gemini-interactions-cloud@t1", stream: true}:       {status: 200, errorEvent: true},
	{scenario: S3, cell: "responses->interactions", profile: "gemini-interactions-cloud@t1", stream: true}:       {status: 200, errorEvent: true},
	{scenario: S2, cell: "responses->chat", profile: "chat-deepseek-kimi-strict@t2", stream: false}:              {status: 400},
	{scenario: S5, cell: "responses->chat", profile: "chat-deepseek-kimi-strict@carrier", stream: false}:         {noCarrier: true},
	{scenario: S2, cell: "responses->chat", profile: "chat-deepseek-kimi-strict@t2", stream: true}:               {status: 400},
	{scenario: S5, cell: "responses->chat", profile: "chat-deepseek-kimi-strict@carrier", stream: true}:          {noCarrier: true},
	{scenario: S5, cell: "responses->chat", profile: "chat-vllm-modern@carrier", stream: false}:                  {noCarrier: true},
	{scenario: S5, cell: "responses->chat", profile: "chat-vllm-modern@carrier", stream: true}:                   {noCarrier: true},
	{scenario: S5, cell: "responses->chat", profile: "chat-llamacpp-quirks@carrier", stream: false}:              {noCarrier: true},
	{scenario: S5, cell: "responses->chat", profile: "chat-llamacpp-quirks@carrier", stream: true}:               {noCarrier: true},
	{scenario: S2, cell: "responses->chat", profile: "chat-gemini-openai-compat@t2", stream: false}:              {status: 400},
	{scenario: S5, cell: "responses->chat", profile: "chat-gemini-openai-compat@carrier", stream: false}:         {noCarrier: true},
	{scenario: S2, cell: "responses->chat", profile: "chat-gemini-openai-compat@t2", stream: true}:               {status: 400},
	{scenario: S5, cell: "responses->chat", profile: "chat-gemini-openai-compat@carrier", stream: true}:          {noCarrier: true},
	{scenario: S5, cell: "responses->chat", profile: "chat-openrouter-details@carrier", stream: false}:           {noCarrier: true},
	{scenario: S5, cell: "responses->chat", profile: "chat-openrouter-details@carrier", stream: true}:            {noCarrier: true},
	{scenario: S5, cell: "responses->chat", profile: "chat-strict-openai-groq@carrier", stream: false}:           {noCarrier: true},
	{scenario: S5, cell: "responses->chat", profile: "chat-strict-openai-groq@carrier", stream: true}:            {noCarrier: true},
	{scenario: S2, cell: "gemini->messages", profile: "anthropic-fable-strict@t1", stream: false}:                {status: 400},
	{scenario: S2, cell: "gemini->messages", profile: "anthropic-fable-strict@t1", stream: true}:                 {status: 400},
	{scenario: S3, cell: "gemini->messages", profile: "anthropic-fable-strict@t1", stream: true}:                 {status: 200, errorEvent: true},
	{scenario: S2, cell: "gemini->responses", profile: "responses-openai-gpt62-strict@t1", stream: false}:        {status: 400},
	{scenario: S3, cell: "gemini->responses", profile: "responses-openai-gpt62-strict@t2", stream: false}:        {status: 400},
	{scenario: S2, cell: "gemini->responses", profile: "responses-openai-gpt62-strict@t1", stream: true}:         {status: 400},
	{scenario: S5, cell: "gemini->responses", profile: "responses-openai-gpt62-strict@main", stream: true}:       {status: 200},
	{scenario: S5, cell: "gemini->gemini", profile: "gemini-gc-strict-v4@main", stream: false}:                   {status: 200},
	{scenario: S5, cell: "gemini->gemini", profile: "gemini-gc-strict-v4@main", stream: true}:                    {status: 200},
	// The interactions upstream's signed thought step currently fails its
	// strict response decode, so the shaper reports an upstream wire error
	// instead of a local 400. The Gemini/Interactions deep-replay milestone
	// owns restoring the old pin.
	{scenario: S2, cell: "gemini->interactions", profile: "gemini-interactions-cloud@t1", stream: false}:     {status: 502},
	{scenario: S2, cell: "gemini->interactions", profile: "gemini-interactions-cloud@t1", stream: true}:      {status: 200, errorEvent: true},
	{scenario: S3, cell: "gemini->interactions", profile: "gemini-interactions-cloud@t1", stream: true}:      {status: 200, errorEvent: true},
	{scenario: S2, cell: "gemini->interactions", profile: "gemini-interactions-developer@t1", stream: false}: {status: 400},
	{scenario: S2, cell: "gemini->interactions", profile: "gemini-interactions-developer@t1", stream: true}:  {status: 400},
	{scenario: S3, cell: "gemini->interactions", profile: "gemini-interactions-developer@t1", stream: true}:  {status: 200, errorEvent: true},
	{scenario: S2, cell: "gemini->chat", profile: "chat-gemini-openai-compat@t1", stream: false}:             {status: 400},
	{scenario: S5, cell: "gemini->chat", profile: "chat-gemini-openai-compat@carrier", stream: false}:        {noCarrier: true},
	{scenario: S2, cell: "gemini->chat", profile: "chat-gemini-openai-compat@t1", stream: true}:              {status: 400},
	{scenario: S5, cell: "gemini->chat", profile: "chat-gemini-openai-compat@carrier", stream: true}:         {noCarrier: true},
	{scenario: S2, cell: "gemini->chat", profile: "chat-openrouter-details@t1", stream: false}:               {status: 400},
	{scenario: S5, cell: "gemini->chat", profile: "chat-openrouter-details@carrier", stream: false}:          {noCarrier: true},
	{scenario: S2, cell: "gemini->chat", profile: "chat-openrouter-details@t1", stream: true}:                {status: 400},
	{scenario: S5, cell: "gemini->chat", profile: "chat-openrouter-details@carrier", stream: true}:           {noCarrier: true},
	// Tool-loop replays of Gemini signatures and chat reasoning are not yet
	// rendered into the chat request, so the strict chat upstreams refuse the
	// second turn. The UpstreamChat first-class replay milestone owns
	// restoring the 200s.
	{scenario: S2, cell: "gemini->chat", profile: "chat-gemini-openai-compat@t2", stream: false}:                     {status: 400},
	{scenario: S2, cell: "gemini->chat", profile: "chat-gemini-openai-compat@t2", stream: true}:                      {status: 400},
	{scenario: S2, cell: "gemini->chat", profile: "chat-deepseek-kimi-strict@t2", stream: false}:                     {status: 400},
	{scenario: S2, cell: "gemini->chat", profile: "chat-deepseek-kimi-strict@t2", stream: true}:                      {status: 400},
	{scenario: S2, cell: "gemini->chat", profile: "chat-deepseek-kimi-strict@t1", stream: false}:                     {status: 400},
	{scenario: S5, cell: "gemini->chat", profile: "chat-deepseek-kimi-strict@carrier", stream: false}:                {noCarrier: true},
	{scenario: S2, cell: "gemini->chat", profile: "chat-deepseek-kimi-strict@t1", stream: true}:                      {status: 400},
	{scenario: S5, cell: "gemini->chat", profile: "chat-deepseek-kimi-strict@carrier", stream: true}:                 {noCarrier: true},
	{scenario: S3, cell: "interactions->messages", profile: "anthropic-fable-strict@t1", stream: false}:              {status: 502},
	{scenario: S3, cell: "interactions->messages", profile: "anthropic-fable-strict@t1", stream: true}:               {status: 200, errorEvent: true},
	{scenario: S3, cell: "interactions->responses", profile: "responses-openai-gpt62-strict@t1", stream: false}:      {status: 502},
	{scenario: S3, cell: "interactions->responses", profile: "responses-openai-gpt62-strict@t1", stream: true}:       {status: 200, errorEvent: true},
	{scenario: S3, cell: "interactions->gemini", profile: "gemini-gc-strict-v4@t1", stream: false}:                   {status: 502},
	{scenario: S5, cell: "interactions->gemini", profile: "gemini-gc-strict-v4@main", stream: true}:                  {status: 400},
	{scenario: S3, cell: "interactions->interactions", profile: "gemini-interactions-cloud@t2", stream: true}:        {status: 200},
	{scenario: S5, cell: "interactions->interactions", profile: "gemini-interactions-cloud@main", stream: true}:      {status: 400},
	{scenario: S2, cell: "interactions->chat", profile: "chat-deepseek-kimi-strict@t2", stream: false}:               {status: 400},
	{scenario: S3, cell: "interactions->chat", profile: "chat-deepseek-kimi-strict@t1", stream: false}:               {status: 502},
	{scenario: S2, cell: "interactions->chat", profile: "chat-deepseek-kimi-strict@t2", stream: true}:                {status: 400},
	{scenario: S3, cell: "interactions->chat", profile: "chat-deepseek-kimi-strict@t1", stream: true}:                {status: 200, errorEvent: true},
	{scenario: S3, cell: "interactions->chat", profile: "chat-vllm-modern@t1", stream: false}:                        {status: 502},
	{scenario: S3, cell: "interactions->chat", profile: "chat-vllm-modern@t1", stream: true}:                         {status: 200, errorEvent: true},
	{scenario: S3, cell: "interactions->chat", profile: "chat-llamacpp-quirks@t1", stream: false}:                    {status: 502},
	{scenario: S3, cell: "interactions->chat", profile: "chat-llamacpp-quirks@t1", stream: true}:                     {status: 200, errorEvent: true},
	{scenario: S2, cell: "interactions->chat", profile: "chat-gemini-openai-compat@t2", stream: false}:               {status: 400},
	{scenario: S5, cell: "interactions->chat", profile: "chat-gemini-openai-compat@carrier", stream: false}:          {noCarrier: true},
	{scenario: S2, cell: "interactions->chat", profile: "chat-gemini-openai-compat@t2", stream: true}:                {status: 400},
	{scenario: S5, cell: "interactions->chat", profile: "chat-gemini-openai-compat@carrier", stream: true}:           {noCarrier: true},
	{scenario: S3, cell: "interactions->chat", profile: "chat-openrouter-details@t1", stream: false}:                 {status: 502},
	{scenario: S3, cell: "interactions->chat", profile: "chat-openrouter-details@t1", stream: true}:                  {status: 200, errorEvent: true},
	{scenario: S5, cell: "interactions->chat", profile: "chat-strict-openai-groq@carrier", stream: false}:            {noCarrier: true},
	{scenario: S5, cell: "interactions->chat", profile: "chat-strict-openai-groq@carrier", stream: true}:             {noCarrier: true},
	{scenario: S5, cell: "messages->interactions", profile: "gemini-interactions-cloud@carrier", stream: true}:       {carrierStatus: 200, carrierErrorEvent: true},
	{scenario: S5, cell: "messages->interactions", profile: "gemini-interactions-developer@carrier", stream: true}:   {carrierStatus: 200, carrierErrorEvent: true},
	{scenario: S5, cell: "responses->messages", profile: "anthropic-fable-strict@carrier", stream: true}:             {carrierStatus: 200, carrierErrorEvent: true},
	{scenario: S5, cell: "responses->messages", profile: "anthropic-cohort-warn@carrier", stream: true}:              {carrierStatus: 200, carrierErrorEvent: true},
	{scenario: S5, cell: "responses->messages", profile: "anthropic-oss-unsigned@carrier", stream: false}:            {carrierStatus: 502},
	{scenario: S5, cell: "responses->messages", profile: "anthropic-oss-unsigned@carrier", stream: true}:             {carrierStatus: 200, carrierErrorEvent: true},
	{scenario: S5, cell: "responses->interactions", profile: "gemini-interactions-cloud@carrier", stream: true}:      {carrierStatus: 200, carrierErrorEvent: true},
	{scenario: S5, cell: "gemini->messages", profile: "anthropic-fable-strict@carrier", stream: true}:                {carrierStatus: 200, carrierErrorEvent: true},
	{scenario: S5, cell: "gemini->interactions", profile: "gemini-interactions-cloud@carrier", stream: true}:         {carrierStatus: 200, carrierErrorEvent: true},
	{scenario: S5, cell: "gemini->interactions", profile: "gemini-interactions-developer@carrier", stream: true}:     {carrierStatus: 200, carrierErrorEvent: true},
	{scenario: S5, cell: "interactions->messages", profile: "anthropic-fable-strict@carrier", stream: false}:         {carrierStatus: 502},
	{scenario: S5, cell: "interactions->messages", profile: "anthropic-fable-strict@carrier", stream: true}:          {carrierStatus: 200, carrierErrorEvent: true},
	{scenario: S5, cell: "interactions->responses", profile: "responses-openai-gpt62-strict@carrier", stream: false}: {carrierStatus: 502},
	{scenario: S5, cell: "interactions->responses", profile: "responses-openai-gpt62-strict@carrier", stream: true}:  {carrierStatus: 200, carrierErrorEvent: true},
	{scenario: S5, cell: "interactions->gemini", profile: "gemini-gc-strict-v4@carrier", stream: false}:              {carrierStatus: 502},
	{scenario: S5, cell: "interactions->chat", profile: "chat-deepseek-kimi-strict@carrier", stream: false}:          {carrierStatus: 502},
	{scenario: S5, cell: "interactions->chat", profile: "chat-deepseek-kimi-strict@carrier", stream: true}:           {carrierStatus: 200, carrierErrorEvent: true},
	{scenario: S5, cell: "interactions->chat", profile: "chat-vllm-modern@carrier", stream: false}:                   {carrierStatus: 502},
	{scenario: S5, cell: "interactions->chat", profile: "chat-vllm-modern@carrier", stream: true}:                    {carrierStatus: 200, carrierErrorEvent: true},
	{scenario: S5, cell: "interactions->chat", profile: "chat-llamacpp-quirks@carrier", stream: false}:               {carrierStatus: 502},
	{scenario: S5, cell: "interactions->chat", profile: "chat-llamacpp-quirks@carrier", stream: true}:                {carrierStatus: 200, carrierErrorEvent: true},
	{scenario: S5, cell: "interactions->chat", profile: "chat-openrouter-details@carrier", stream: false}:            {carrierStatus: 502},
	{scenario: S5, cell: "interactions->chat", profile: "chat-openrouter-details@carrier", stream: true}:             {carrierStatus: 200, carrierErrorEvent: true},
	{scenario: S5, cell: "interactions->responses", profile: "responses-openresponses-vllm@carrier", stream: false}:  {noCarrier: true},
	{scenario: S5, cell: "interactions->responses", profile: "responses-openresponses-vllm@carrier", stream: true}:   {noCarrier: true},
}

// scenarioDefaults is each scenario's default expected outcome.
var scenarioDefaults = map[scenario]func(stream bool) outcome{
	S1: func(bool) outcome { return outcome{status: 200} },
	S2: func(bool) outcome { return outcome{status: 200} },
	S3: func(bool) outcome { return outcome{status: 200} },
	S4: func(bool) outcome { return outcome{status: 200} },
	S5: func(stream bool) outcome {
		if stream {
			return outcome{status: 200, errorEvent: true}
		}
		return outcome{status: 400}
	},
	S6: func(bool) outcome { return outcome{} },
}

// expect resolves one cell's pinned outcome.
func expect(s scenario, cell matrixCell, profile string, stream bool) outcome {
	if o, ok := expectationOverrides[expectationKey{scenario: s, cell: cellKey(cell), profile: profile, stream: stream}]; ok {
		return o
	}
	return scenarioDefaults[s](stream)
}

// multiHopOverrides pins each multi-hop scenario hop's current outcome.
var multiHopOverrides = map[string]outcome{
	"messages_client_responses_gemini_responses/return": {status: 400},
}

// expectMultiHop resolves one hop's pinned outcome.
func expectMultiHop(key string) outcome {
	if o, ok := multiHopOverrides[key]; ok {
		return o
	}
	return outcome{status: 200}
}

// stepKey returns a copy of key whose profile carries a step suffix, so each
// check inside a multi-turn scenario is pinned independently.
func stepKey(key expectationKey, step string) expectationKey {
	key.profile = key.profile + "@" + step
	return key
}

// expectStep resolves one step's pinned outcome.
func expectStep(s scenario, cell matrixCell, profile, step string, stream bool) outcome {
	return expect(s, cell, profile+"@"+step, stream)
}

// checkHop compares one multi-hop hop and reports a copy-pasteable PIN line.
// It reports whether the hop matched its pin.
func checkHop(t *testing.T, dialect clientDialect, key string, res httpResult) bool {
	t.Helper()
	want := expectMultiHop(key)
	errorEvent := res.Status == 200 && streamHasErrorEvent(dialect, res.Body)
	if res.Status != want.status || errorEvent != want.errorEvent {
		t.Errorf("PIN MH %s status=%d errorEvent=%v (pinned %d %v; body %s)", key, res.Status, errorEvent, want.status, want.errorEvent, truncate(res.Body, 400))
	}
	return res.Status == want.status && errorEvent == want.errorEvent
}

// checkOutcome compares an observed result with its pinned outcome and
// reports mismatches in a copy-pasteable PIN form. identity, when non-nil,
// is the S2 tool-identity survival result.
func checkOutcome(t *testing.T, key expectationKey, want outcome, res httpResult, _ turnResult, consumeErr error, identity ...bool) bool {
	t.Helper()
	errorEvent := consumeErr != nil
	if res.Status == 200 && !errorEvent {
		errorEvent = streamHasErrorEvent(dialectOfCell(key.cell), res.Body)
	}
	identityLost := false
	if len(identity) > 0 {
		identityLost = !identity[0]
	}
	observed := outcome{status: res.Status, errorEvent: errorEvent, identityLost: identityLost}
	if !want.accepts(observed) {
		t.Errorf("PIN %s %s %s %s status=%d errorEvent=%v identityLost=%v (pinned status=%d errorEvent=%v identityLost=%v; body %s; err %v)",
			key.scenario, key.cell, key.profile, streamName(key.stream),
			res.Status, errorEvent, identityLost, want.status, want.errorEvent, want.identityLost,
			truncate(res.Body, 600), consumeErr)
		return false
	}
	return true
}

// dialectOfCell recovers the client dialect from a cell key.
func dialectOfCell(cell string) clientDialect {
	if i := strings.Index(cell, "->"); i > 0 {
		return clientDialect(cell[:i])
	}
	return ""
}
