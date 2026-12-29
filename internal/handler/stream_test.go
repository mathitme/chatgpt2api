package handler

import "testing"

func TestStreamRequested(t *testing.T) {
	for _, value := range []any{true, "true", "TRUE", "1"} {
		if !streamRequested(value) {
			t.Errorf("streamRequested(%v) = false, want true", value)
		}
	}
	for _, value := range []any{false, "false", "0", nil, 1} {
		if streamRequested(value) {
			t.Errorf("streamRequested(%v) = true, want false", value)
		}
	}
}
