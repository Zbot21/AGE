package mcp

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Zbot21/AGE/pkg/abi"
)

// Built-in tools and arguments. A cartridge cannot use these names.
const (
	toolWait    = "wait_for_turn"
	toolChannel = "read_channel"

	argRequestID = "request_id"
	argBasisStep = "basis_step"
	argRationale = "rationale"
)

var (
	toolName  = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)
	ownArgs   = []string{argRequestID, argBasisStep, argRationale}
	serverSet = []string{"actor_id", "role", "model_id", "observed_view_hash"} // the server knows these; a client's word is dropped
)

type object = map[string]any

func integer(description string) object {
	return object{"type": "integer", "minimum": 0, "description": description}
}

// schema encodes an input schema. Map keys come out sorted, so equal schemas
// have equal bytes.
func schema(props object, required ...string) json.RawMessage {
	if required == nil {
		required = []string{}
	}
	b, err := json.Marshal(object{"type": "object", "properties": props, "required": required, "additionalProperties": false})
	if err != nil {
		panic(err) // nothing but strings and integers goes in
	}
	return b
}

// compileVerb turns a verb of the cartridge into a tool. legal, by parameter,
// narrows dynamic enums to the choices of the moment; without it the schema is
// the same on every turn.
func compileVerb(v abi.VerbSpec, needRationale bool, legal map[string][]string) (*sdk.Tool, error) {
	if !toolName.MatchString(v.Name) || v.Name == toolWait || v.Name == toolChannel {
		return nil, fmt.Errorf("mcp: verb %q cannot be a tool: the name is reserved or not made of letters, digits, _, - and .", v.Name)
	}
	props := object{
		argRequestID: object{"type": "string", "minLength": 1, "description": "A new unique ID for this action. To retry after a timeout, repeat the call with the same ID: the action happens only once."},
		argBasisStep: integer("The step of the state you decided on (state.step)."),
		argRationale: object{"type": "string", "description": "Why you chose this. It is kept for the story of the run; no other player sees it."},
	}
	required := []string{argRequestID, argBasisStep}
	if needRationale {
		required = append(required, argRationale)
		props[argRationale].(object)["minLength"] = 1
	}
	for _, p := range v.Params {
		if slices.Contains(ownArgs, p.Name) {
			return nil, fmt.Errorf("mcp: verb %q cannot be a tool: its parameter %q has a reserved name", v.Name, p.Name)
		}
		s := object{"type": "string"}
		text := p.Description
		switch p.Type {
		case "int":
			s["type"] = "integer"
			if p.Min != nil {
				s["minimum"] = *p.Min
			}
			if p.Max != nil {
				s["maximum"] = *p.Max
			}
		case "bool":
			s["type"] = "boolean"
		case "enum":
			s["enum"] = p.Enum
		case "dynamic_enum":
			if len(legal[p.Name]) > 0 {
				s["enum"] = legal[p.Name]
			}
			text = strings.TrimSpace(fmt.Sprintf("%s (The legal choices of the moment are in affordances, under dynamic_enums.%s.)", text, p.Name))
		}
		if text != "" {
			s["description"] = text
		}
		props[p.Name] = s
		if p.Required {
			required = append(required, p.Name)
		}
	}
	no := false
	return &sdk.Tool{Name: v.Name, Description: v.Description, InputSchema: schema(props, required...),
		Annotations: &sdk.ToolAnnotations{IdempotentHint: true, OpenWorldHint: &no}}, nil
}

func waitTool() *sdk.Tool {
	return &sdk.Tool{
		Name:        toolWait,
		Description: "Block until something that concerns you happens after since_step: your turn comes, your action is settled, or you see an event. Returns your state then. status is ready, pending (nothing yet: call again) or ended. Without since_step it returns your state at once.",
		InputSchema: schema(object{"since_step": integer("The last step you know of (state.step).")}),
		Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true},
	}
}

func channelTool() *sdk.Tool {
	return &sdk.Tool{
		Name:        toolChannel,
		Description: "Read the messages of a channel that you may read, oldest first, however old they are. Reading costs no turn. To continue, pass next_after_seq as after_seq while more is true.",
		InputSchema: schema(object{
			"channel_id": object{"type": "string", "description": "The channel, as in your state."},
			"after_seq":  integer("Return only messages after this sequence number; 0 by default."),
			"limit":      object{"type": "integer", "minimum": 1, "maximum": 200, "description": "How many messages at most; 50 by default."},
		}, "channel_id"),
		Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true},
	}
}
