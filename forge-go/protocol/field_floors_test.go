package protocol

import (
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/rustic-ai/forge/forge-go/version"
)

func frozenMessageFields(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile("testdata/frozen_message_fields.txt")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, line)
		}
	}
	return out
}

// messageFieldProblems compares the fields with the frozen list and the core
// floor table: a new field must be omitempty and have a floor; a frozen field
// must still exist; a floor must name a field.
func messageFieldProblems(fields []MessageField, frozen []string, floors map[string]string) []string {
	have := map[string]bool{}
	isFrozen := map[string]bool{}
	for _, name := range frozen {
		isFrozen[name] = true
	}
	var problems []string
	for _, field := range fields {
		have[field.Name] = true
		if isFrozen[field.Name] {
			continue
		}
		if !field.OmitEmpty {
			problems = append(problems, "new field "+field.Name+" is not omitempty")
		}
		if _, ok := floors[field.Name]; !ok {
			problems = append(problems, "new field "+field.Name+" has no entry in CoreFieldFloors")
		}
	}
	for _, name := range frozen {
		if !have[name] {
			problems = append(problems, "frozen field "+name+" changed or was removed")
		}
	}
	for name := range floors {
		if !have[name] {
			problems = append(problems, "floor entry "+name+" names no field")
		}
	}
	sort.Strings(problems)
	return problems
}

func TestFrozenMessageFields(t *testing.T) {
	for _, problem := range messageFieldProblems(MessageFields(), frozenMessageFields(t), CoreFieldFloors) {
		t.Error(problem)
	}
}

func TestFrozenMessageFieldTestCatchesChanges(t *testing.T) {
	frozen := []string{"Message.id", "Message.format"}
	floors := map[string]string{"Message.presentation": "1.5.7"}
	fields := []MessageField{{Name: "Message.id"}, {Name: "Message.format"}, {Name: "Message.presentation", OmitEmpty: true}}
	if problems := messageFieldProblems(fields, frozen, floors); len(problems) != 0 {
		t.Fatalf("unexpected problems: %v", problems)
	}
	// Added without omitempty, with a floor.
	written := []MessageField{{Name: "Message.id"}, {Name: "Message.format"}, {Name: "Message.presentation"}}
	if problems := messageFieldProblems(written, frozen, floors); len(problems) != 1 || !strings.Contains(problems[0], "not omitempty") {
		t.Fatalf("a field written when unset was not caught: %v", problems)
	}
	// Added with omitempty, without a floor.
	unfloored := append(append([]MessageField{}, fields...), MessageField{Name: "Message.turn", OmitEmpty: true})
	if problems := messageFieldProblems(unfloored, frozen, floors); len(problems) != 1 || !strings.Contains(problems[0], "Message.turn has no entry") {
		t.Fatalf("a field without a floor was not caught: %v", problems)
	}
	// A frozen field renamed.
	renamed := []MessageField{{Name: "Message.id"}, {Name: "Message.fmt"}, {Name: "Message.presentation", OmitEmpty: true}}
	if problems := messageFieldProblems(renamed, frozen, floors); len(problems) != 3 {
		t.Fatalf("a renamed frozen field was not caught: %v", problems)
	}
}

func TestCoreFieldFloorsAreVersions(t *testing.T) {
	for field, floor := range CoreFieldFloors {
		if !version.ValidVersion(floor) {
			t.Errorf("%s: floor %q is not a version", field, floor)
		}
	}
	if got := MaxCoreFieldFloor(); got != "1.5.7" {
		t.Fatalf("MaxCoreFieldFloor() = %q, want 1.5.7", got)
	}
}
