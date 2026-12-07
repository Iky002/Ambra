package compatmedia

import (
	"testing"
)

func TestDefaultFfmpegOptionsIncludesEnableAV1EncodingFalse(t *testing.T) {
	opts := defaultFfmpegOptions()
	v, ok := opts["EnableAV1Encoding"]
	if !ok {
		t.Fatalf("expected EnableAV1Encoding key in defaultFfmpegOptions()")
	}
	enabled, isBool := v.(bool)
	if !isBool || enabled {
		t.Fatalf("expected EnableAV1Encoding default to be false, got %#v", v)
	}
}
