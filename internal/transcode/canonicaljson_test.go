package transcode

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCanonicalJSON(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{"sorted keys", `{"b":1,"a":2}`, `{"a":2,"b":1}`},
		{"nested", `{"z":{"y":1,"x":[3,2]},"a":null}`, `{"a":null,"z":{"x":[3,2],"y":1}}`},
		{"array order preserved", `[2,1,2]`, `[2,1,2]`},
		{"exact number tokens", `{"n":1e2,"m":1.50,"k":-0}`, `{"k":-0,"m":1.50,"n":1e2}`},
		{"large numbers never round", `{"n":123456789012345678901234567890}`, `{"n":123456789012345678901234567890}`},
		{"string escapes stable", `{"s":"a\"b\\c\nd"}`, `{"s":"a\"b\\c\nd"}`},
		{"empty containers", `{"o":{},"a":[]}`, `{"a":[],"o":{}}`},
		{"whitespace normalized", "{\n  \"a\" : 1 ,\t\"b\" : [ 1 , 2 ] }", `{"a":1,"b":[1,2]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := CanonicalJSON([]byte(tc.input))
			if err != nil {
				t.Fatalf("CanonicalJSON(%s): %v", tc.input, err)
			}
			if string(got) != tc.want {
				t.Fatalf("CanonicalJSON(%s) = %s, want %s", tc.input, got, tc.want)
			}
			again, err := CanonicalJSON(got)
			if err != nil || string(again) != string(got) {
				t.Fatalf("not idempotent: %s -> %s (%v)", got, again, err)
			}
		})
	}

	t.Run("an omitted member differs from an explicit null", func(t *testing.T) {
		empty, err := CanonicalJSON([]byte(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		null, err := CanonicalJSON([]byte(`{"a":null}`))
		if err != nil {
			t.Fatal(err)
		}
		if string(empty) == string(null) {
			t.Fatalf("omitted and null collapsed: %s", empty)
		}
	})

	t.Run("a lossy string is refused", func(t *testing.T) {
		if _, err := CanonicalJSON([]byte(`{"s":"\ud800"}`)); err == nil {
			t.Fatal("lone surrogate accepted")
		}
	})

	t.Run("trailing value is refused", func(t *testing.T) {
		if _, err := CanonicalJSON([]byte(`{} {}`)); err == nil {
			t.Fatal("trailing value accepted")
		}
	})

	t.Run("invalid JSON is refused", func(t *testing.T) {
		if _, err := CanonicalJSON([]byte(`{"a":`)); err == nil {
			t.Fatal("truncated document accepted")
		}
	})

	t.Run("decoded values encode identically", func(t *testing.T) {
		var value any
		decoder := json.NewDecoder(strings.NewReader(`{"b":2,"a":[1,null]}`))
		decoder.UseNumber()
		if err := decoder.Decode(&value); err != nil {
			t.Fatal(err)
		}
		got, err := CanonicalJSONValue(value)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != `{"a":[1,null],"b":2}` {
			t.Fatalf("CanonicalJSONValue = %s", got)
		}
	})
}
