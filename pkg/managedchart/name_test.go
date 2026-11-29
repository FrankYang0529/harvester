package managedchart

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// The cases up to "avoid special characters" are Rancher v2.15.3's
// TestSafeConcatName (pkg/capr/common_test.go).
func TestSafeConcatName(t *testing.T) {
	tests := []struct {
		name      string
		maxLength int
		input     []string
		want      string
	}{
		{
			name:      "max k8s name shortening",
			maxLength: 63,
			input:     []string{"very", "long", "name", "to", "test", "shortening", "behavior", "this", "should", "exceed", "max", "k8s", "name", "length"},
			want:      "very-long-name-to-test-shortening-behavior-this-should-ex-e8118",
		},
		{
			name:      "max helm release name shortening",
			maxLength: 53,
			input:     []string{"long", "cluster", "name", "testing", "managed", "system-upgrade", "controller", "fleet", "agent"},
			want:      "long-cluster-name-testing-managed-system-upgrad-0beef",
		},
		{
			name:      "max length smaller than hash size should concat and shorten but not hash",
			maxLength: 3,
			input:     []string{"this", "will", "not", "be", "hashed"},
			want:      "thi",
		},
		{
			name:      "concat but not shorten",
			maxLength: 90,
			input:     []string{"simple", "concat", "no", "hash", "needed"},
			want:      "simple-concat-no-hash-needed",
		},
		{
			name:      "no max length, no output",
			maxLength: 0,
			input:     []string{"input"},
			want:      "",
		},
		{
			name:      "input equal to hash length should return hash without leading '-'",
			maxLength: 6,
			input:     []string{"input", "s"},
			want:      "deab5",
		},
		{
			name:      "avoid special characters",
			maxLength: 8,
			input:     []string{"a", "&", "b", "=", "c"},
			want:      "a-359087",
		},
		{
			name:      "Harvester ManagedChart",
			maxLength: MaxHelmReleaseNameLength,
			input:     []string{"mcc", "harvester-crd"},
			want:      "mcc-harvester-crd",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, SafeConcatName(tt.maxLength, tt.input...))
		})
	}
}
