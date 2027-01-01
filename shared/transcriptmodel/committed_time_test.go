package transcript

import (
	"testing"
)

func TestValidateCommittedAtUnixMsAcceptsJavaScriptDateRange(t *testing.T) {
	tests := []int64{
		-8_640_000_000_000_000,
		-1,
		0,
		1,
		8_640_000_000_000_000,
	}
	for _, value := range tests {
		value := CommittedAtUnixMs(value)
		t.Run(string(rune(value)), func(t *testing.T) {
			if err := ValidateCommittedAtUnixMs(&value); err != nil {
				t.Fatalf("ValidateCommittedAtUnixMs(%d): %v", value, err)
			}
		})
	}
	if err := ValidateCommittedAtUnixMs(nil); err != nil {
		t.Fatalf("ValidateCommittedAtUnixMs(nil): %v", err)
	}
}

func TestValidateCommittedAtUnixMsRejectsOutsideJavaScriptDateRange(t *testing.T) {
	for _, value := range []int64{
		-8_640_000_000_000_001,
		8_640_000_000_000_001,
	} {
		value := CommittedAtUnixMs(value)
		if err := ValidateCommittedAtUnixMs(&value); err == nil {
			t.Fatalf("ValidateCommittedAtUnixMs(%d) succeeded", value)
		}
	}
}

func TestCommittedAtUnixMsJSONDecodingIsStructuralAndValidateOwnsRange(t *testing.T) {
	var decoded CommittedAtUnixMs
	if err := decoded.UnmarshalJSON([]byte(` ` + "9223372036854775807" + ` `)); err != nil {
		t.Fatalf("structural timestamp decode failed: %v", err)
	}
	if decoded.UnixMs() != 9_223_372_036_854_775_807 {
		t.Fatalf("decoded timestamp = %d", decoded.UnixMs())
	}
	if err := decoded.Validate(); err == nil {
		t.Fatal("Validate accepted out-of-range timestamp")
	}
}
