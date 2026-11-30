package wire

import "testing"

func TestHelperDetectorNullString(t *testing.T) {
	var n NullOmitString
	if err := n.UnmarshalJSON([]byte(" null ")); err != nil || n != "" {
		t.Fatalf("null decode = %q %v", n, err)
	}
	if err := n.UnmarshalJSON([]byte(`"x"`)); err != nil || n != "x" {
		t.Fatalf("string decode = %q %v", n, err)
	}
	out, err := n.MarshalJSON()
	if err != nil || string(out) != `"x"` {
		t.Fatalf("MarshalJSON = %s %v", out, err)
	}
}
