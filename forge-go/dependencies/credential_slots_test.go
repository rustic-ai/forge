package dependencies

import (
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/version"
)

const slotsHeader = `id: com.example.chat
version: 1.0.0
display_name: Chat
class_name: chat.Resolver
provided_type: test.Chat
`

func TestCredentialSlotsAreChecked(t *testing.T) {
	ok := slotsHeader + `credential_slots:
- env: OPENAI_API_KEY
  label: OpenAI-compatible key
presets:
- id: openai
  display_name: OpenAI
  requirements:
    secrets:
    - key: OPENAI_API_KEY
      env: OPENAI_API_KEY
`
	impl, err := ParseImplementation([]byte(ok), "ok")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if impl.Slot("OPENAI_API_KEY") == nil || impl.Slot("OPENAI_API_KEY").Label != "OpenAI-compatible key" {
		t.Fatalf("slot not read: %+v", impl.CredentialSlots)
	}
	row, err := impl.Record(SourceBuiltin, "", "")
	if err != nil {
		t.Fatal(err)
	}
	back, err := FromRecord(row)
	if err != nil || len(back.CredentialSlots) != 1 {
		t.Fatalf("slots don't survive storage: %v %+v", err, back)
	}

	for name, tc := range map[string]struct{ body, want string }{
		"a preset outside the slots": {slotsHeader + `credential_slots:
- env: OPENAI_API_KEY
  label: OpenAI
presets:
- id: other
  display_name: Other
  requirements:
    secrets:
    - key: GROQ_API_KEY
      env: GROQ_API_KEY
`, "GROQ_API_KEY, which isn't one of the credential_slots"},
		"a platform variable": {slotsHeader + `credential_slots:
- env: FORGE_MANAGER_API_TOKEN
  label: Token
`, "FORGE_MANAGER_API_TOKEN is set by Forge"},
		"a slot twice": {slotsHeader + `credential_slots:
- env: A_KEY
  label: A
- env: A_KEY
  label: A again
`, "name A_KEY more than once"},
		"a slot without a label": {slotsHeader + `credential_slots:
- env: A_KEY
`, "credential_slots[0].label is required"},
	} {
		_, err := ParseImplementation([]byte(tc.body), name)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", name, err, tc.want)
		}
	}
}

// An older Forge refuses the field readably: the strict parse names the
// Forge an implementation needs.
func TestCredentialSlotsNeedTheirForge(t *testing.T) {
	body := slotsHeader + "engines:\n  forge: \">=99.0.0\"\nunknown_future_field: true\n"
	_, err := ParseImplementation([]byte(body), "future")
	if err == nil || !strings.Contains(err.Error(), "it needs Forge >=99.0.0; this is "+version.Version) {
		t.Fatalf("got %v", err)
	}
}
