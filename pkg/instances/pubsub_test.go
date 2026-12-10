package instances

import (
	"strings"
	"testing"
)

func TestUpdateDataQuerySkipsNullPayload(t *testing.T) {
	if !strings.Contains(updateDataQuery, "FILTER IS_OBJECT(raw)") {
		t.Fatal("null data must not reach UPDATE")
	}
	if !strings.Contains(updateDataQuery, `IS_OBJECT(raw) ? UNSET(raw, "_authoritative_dates", "_patch") : {}`) {
		t.Fatal("null data must become an empty object before ATTRIBUTES")
	}
}
