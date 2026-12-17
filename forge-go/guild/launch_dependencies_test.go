package guild

import (
	"testing"

	"github.com/rustic-ai/forge/forge-go/protocol"
)

func TestALaunchWithNoPersonRecordsEveryonesDefaults(t *testing.T) {
	spec := &protocol.GuildSpec{}
	SetDependencyDefaultsOf(spec, "")
	if _, ok := spec.Properties[DependencyDefaultsOfProperty]; !ok {
		t.Fatal("a launch with no person records no property, so its stored chat would later read its owner's defaults")
	}
}
