package runner

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Zbot21/AGE/pkg/store"
)

const defaultMaxChronicleBytes = 16384

// BoundChronicleEvents returns the most recent suffix of events whose JSON
// representation fits within maxBytes, reporting whether older events were omitted.
func BoundChronicleEvents(events []store.ActorEvent, maxBytes int) ([]store.ActorEvent, bool) {
	if len(events) == 0 || maxBytes <= 0 {
		return events, false
	}
	full, err := json.Marshal(events)
	if err == nil && len(full) <= maxBytes {
		return events, false
	}
	// Walk backwards from the newest event, keeping as many recent events as fit.
	used := 2 // "[]"
	start := len(events)
	for i := len(events) - 1; i >= 0; i-- {
		b, err := json.Marshal(events[i])
		if err != nil {
			continue
		}
		need := len(b)
		if start < len(events) {
			need++ // comma
		}
		if used+need > maxBytes {
			break
		}
		used += need
		start = i
	}
	if start == len(events) {
		// Even the single newest event exceeded maxBytes; include it alone so context isn't empty.
		return events[len(events)-1:], len(events) > 1
	}
	return events[start:], start > 0
}

// AudienceRationaleInstruction is the standardized, non-refusal-triggering
// rationale instruction mandated by Phase 1.5 Section 3.3.
const AudienceRationaleInstruction = "one short sentence explaining why you chose this move, for the audience of the match"

// TruncateState deterministically truncates serialized state JSON to maxBytes
// on a valid UTF-8 boundary, reporting whether truncation occurred.
func TruncateState(raw []byte, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(raw) <= maxBytes {
		return string(raw), false
	}
	const marker = "\n... [state truncated to max_state_bytes]"
	cut := maxBytes - len(marker)
	if cut < 0 {
		cut = maxBytes
		for cut > 0 && !utf8.RuneStart(raw[cut]) {
			cut--
		}
		return string(raw[:cut]), true
	}
	for cut > 0 && !utf8.RuneStart(raw[cut]) {
		cut--
	}
	return string(raw[:cut]) + marker, true
}

// ClampNotebook clamps a notebook string deterministically to maxBytes on a valid UTF-8 boundary.
func ClampNotebook(content string, maxBytes int) string {
	if maxBytes <= 0 || len(content) <= maxBytes {
		return content
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(content[cut]) {
		cut--
	}
	return content[:cut]
}

// PrepareActionTools adapts AGE's MCP tools for direct API runners:
//   - Drops wait_for_turn (the orchestrator manages wakes).
//   - Rewrites rationale description to AudienceRationaleInstruction.
//   - Makes request_id and basis_step optional for the model (the runner injects
//     the authoritative launch-unique request_id and basis_step before calling MCP).
//   - Adds optional notebook_update string parameter on action tools so seats can
//     update their durable step-indexed notebook alongside choosing a move.
func PrepareActionTools(mcpTools []*sdk.Tool, requireRationale bool, notebookMaxBytes int) []*sdk.Tool {
	out := make([]*sdk.Tool, 0, len(mcpTools))
	for _, t := range mcpTools {
		if t.Name == "wait_for_turn" {
			continue
		}
		cloned := *t
		if t.Name == "read_channel" {
			out = append(out, &cloned)
			continue
		}
		schemaMap := map[string]any{}
		if raw, err := json.Marshal(t.InputSchema); err == nil {
			_ = json.Unmarshal(raw, &schemaMap)
		}
		props, _ := schemaMap["properties"].(map[string]any)
		if props == nil {
			props = map[string]any{}
			schemaMap["properties"] = props
		}
		// Remove request_id and basis_step from model-facing schema so the runner
		// injects the authoritative launch-unique request_id and basis_step.
		delete(props, "request_id")
		delete(props, "basis_step")

		// Standardize rationale prompt wording (audience-facing, never "private confessional").
		rationaleSchema := map[string]any{
			"type":        "string",
			"description": AudienceRationaleInstruction,
		}
		if requireRationale {
			rationaleSchema["minLength"] = 1
		}
		props["rationale"] = rationaleSchema

		// Optional notebook_update field persisted to seat_notebooks by the orchestrator.
		props["notebook_update"] = map[string]any{
			"type":        "string",
			"description": fmt.Sprintf("Optional updated working notes for your future turns (max %d bytes). Replaces your previous notebook.", notebookMaxBytes),
		}

		// Filter required list: drop request_id and basis_step, ensure rationale if required.
		reqSet := map[string]bool{}
		var reqList []string
		if rawReq, ok := schemaMap["required"].([]any); ok {
			for _, item := range rawReq {
				s, _ := item.(string)
				if s == "" || s == "request_id" || s == "basis_step" {
					continue
				}
				if !reqSet[s] {
					reqSet[s] = true
					reqList = append(reqList, s)
				}
			}
		}
		if requireRationale && !reqSet["rationale"] {
			reqList = append(reqList, "rationale")
		}
		if reqList == nil {
			reqList = []string{}
		}
		schemaMap["required"] = reqList
		schemaMap["additionalProperties"] = false

		if encoded, err := json.Marshal(schemaMap); err == nil {
			cloned.InputSchema = json.RawMessage(encoded)
		}
		out = append(out, &cloned)
	}
	return out
}

// BuildSystemPrompt builds the static cached system prefix:
// cartridge rules.md + seat identity/role + audience-rationale instruction + notebook guidance.
// When jsonFallback is true, tool schemas and the strict JSON output contract are appended.
func BuildSystemPrompt(tc *TurnContext, jsonFallback bool, tools []*sdk.Tool) string {
	return buildSystemPrompt(tc, jsonFallback, tools, notebookFieldInstruction(tc))
}

// BuildSystemPromptParts returns the system prompt in two parts, for providers
// that cache by prefix: the rules, the same for every seat, and what is the seat's own.
func BuildSystemPromptParts(tc *TurnContext) (rules, seat string) {
	seatOnly := *tc
	seatOnly.Rules = ""
	if r := strings.TrimSpace(tc.Rules); r != "" {
		rules = "## Game Rules\n\n" + r + "\n"
	}
	return rules, BuildSystemPrompt(&seatOnly, false, nil)
}

func notebookFieldInstruction(tc *TurnContext) string {
	return fmt.Sprintf("Notebook memory: you may update your durable working notes (up to %d bytes) via the optional notebook_update field when submitting your move.", tc.NotebookMaxBytes)
}

func buildSystemPrompt(tc *TurnContext, jsonFallback bool, tools []*sdk.Tool, notebookInstruction string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are actor %q playing role %q in a turn-based AGE simulation.\n", tc.ActorID, tc.Role)
	fmt.Fprintf(&b, "Rationale rule: fill the rationale field with %s. (Other players never see your rationale.)\n", AudienceRationaleInstruction)
	if tc.RequireRationale {
		b.WriteString("A non-empty rationale is REQUIRED on every action.\n")
	}
	b.WriteString(notebookInstruction + " Each turn is fresh; rely on your notebook and the current state.\n")
	b.WriteString("Choose exactly one legal action from your current affordances.\n")

	if strings.TrimSpace(tc.Rules) != "" {
		b.WriteString("\n## Game Rules\n\n")
		b.WriteString(strings.TrimSpace(tc.Rules))
		b.WriteByte('\n')
	}

	if jsonFallback {
		b.WriteString("\n## Available Tools (JSON Mode)\n\n")
		b.WriteString("Respond with ONLY a single JSON object (no extra prose) matching:\n")
		b.WriteString(`{"tool": "<tool_name>", "args": { ... }, "rationale": "<one short sentence for the audience>", "notebook_update": "<optional notes>"}`)
		b.WriteString("\n\nTool definitions:\n")
		for _, t := range tools {
			raw, _ := json.Marshal(t.InputSchema)
			fmt.Fprintf(&b, "- %s: %s\n  parameters: %s\n", t.Name, t.Description, string(raw))
		}
	}
	return b.String()
}

// BuildTurnPrompt constructs the bounded, append-free dynamic turn context:
// current StateSnapshot (bounded to max_state_bytes), new visible chronicle events,
// live Affordances, latest Seat Notebook entry, and any validation feedback from a retry.
func BuildTurnPrompt(tc *TurnContext) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## Turn Context (step %d, time %d)\n", tc.State.Step, tc.State.Time)
	if tc.PrevError != "" {
		fmt.Fprintf(&b, "\n### Previous Attempt Feedback\nYour previous attempt was not accepted: %s\nPlease submit a valid legal action now.\n", tc.PrevError)
	}

	b.WriteString("\n### Current Affordances (Legal Choices Now)\n")
	affJSON, _ := json.Marshal(tc.Affordances)
	b.Write(affJSON)
	b.WriteByte('\n')

	if tc.Notebook != "" {
		b.WriteString("\n### Your Seat Notebook\n")
		b.WriteString(ClampNotebook(tc.Notebook, tc.NotebookMaxBytes))
		b.WriteByte('\n')
	}

	if len(tc.Chronicle) > 0 {
		maxChronBytes := defaultMaxChronicleBytes
		if tc.StateJSON != "" && len(tc.StateJSON) > maxChronBytes {
			maxChronBytes = len(tc.StateJSON)
		}
		bounded, omitted := BoundChronicleEvents(tc.Chronicle, maxChronBytes)
		b.WriteString("\n### New Visible Chronicle Events\n")
		if omitted {
			fmt.Fprintf(&b, "(Showing most recent %d of %d new events)\n", len(bounded), len(tc.Chronicle))
		}
		evJSON, _ := json.Marshal(bounded)
		b.Write(evJSON)
		b.WriteByte('\n')
	}

	b.WriteString("\n### Current State Snapshot\n")
	b.WriteString(tc.StateJSON)
	b.WriteByte('\n')

	fmt.Fprintf(&b, "\nChoose your move now. Remember: rationale should be %s.\n", AudienceRationaleInstruction)
	return b.String()
}

// BuildHarnessPrompt builds the full single-turn prompt written to AGE_PROMPT_FILE
// for stateless per-turn CLI harness invocations.
func BuildHarnessPrompt(tc *TurnContext) string {
	var b strings.Builder
	// The MCP tools take no notebook_update argument, so a harness seat hands its
	// notes over in its closing message.
	b.WriteString(buildSystemPrompt(tc, false, nil, fmt.Sprintf(
		"Notebook memory: to update your durable working notes (up to %d bytes), wait until your move is accepted, then end with a final message that is only the JSON object {\"notebook_update\": \"<your notes>\"}. It replaces your previous notebook.", tc.NotebookMaxBytes)))
	b.WriteString("\n## MCP Action Details For This Turn\n")
	fmt.Fprintf(&b, "- Submit exactly ONE action tool call to the AGE MCP server.\n")
	fmt.Fprintf(&b, "- Use request_id: %q\n", tc.RequestID)
	// The host answers a repeated request_id with its first outcome, a rejection included.
	fmt.Fprintf(&b, "- If an action is rejected, correct it and send it with a new request_id: %q, then %q, and so on\n", tc.RequestID+"-r2", tc.RequestID+"-r3")
	fmt.Fprintf(&b, "- Use basis_step: %d\n", tc.BasisStep)
	fmt.Fprintf(&b, "- Provide rationale: %s\n", AudienceRationaleInstruction)
	b.WriteString("- Do NOT call wait_for_turn or submit a second action after your move is accepted.\n\n")
	b.WriteString(BuildTurnPrompt(tc))
	return b.String()
}
