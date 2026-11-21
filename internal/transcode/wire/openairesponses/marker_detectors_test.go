package openairesponses

import (
	"reflect"
	"testing"
)

// These detectors assert the concrete union membership at runtime via the
// method set. A marker method removed from a type changes that type's method
// set, so the named detector fails even when the rest of the package still
// compiles (other implementations keep the interface satisfied).
func TestUnionMarkerDetectors(t *testing.T) {
	for _, tc := range []struct {
		iface  reflect.Type
		impl   reflect.Type
		expect bool
		name   string
	}{
		{reflect.TypeOf((*InputContentPart)(nil)).Elem(), reflect.TypeOf(InputText{}), true, "InputText"},
		{reflect.TypeOf((*InputContentPart)(nil)).Elem(), reflect.TypeOf(&OutputText{}), true, "InputText-OutputText"},
		{reflect.TypeOf((*InputItem)(nil)).Elem(), reflect.TypeOf(&EasyInputMessage{}), true, "EasyInputMessage"},
		{reflect.TypeOf((*OutputContentPart)(nil)).Elem(), reflect.TypeOf(&OutputText{}), true, "OutputContentPart-OutputText"},
		{reflect.TypeOf((*OutputItem)(nil)).Elem(), reflect.TypeOf(&OutputMessage{}), true, "OutputMessage"},
	} {
		if got := tc.impl.Implements(tc.iface); got != tc.expect {
			t.Fatalf("%s implements union = %v, want %v", tc.name, got, tc.expect)
		}
	}
}

// The union marker methods must stay inert. These direct calls bind the
// exact marker bodies used on the input and output unions; a body that
// panics would break every conversion through those unions.
func TestUnionMarkerInertnessDetectors(t *testing.T) {
	var inputPart InputContentPart = &OutputText{}
	inputPart.isInputContentPart()
	var inputItem InputItem = &EasyInputMessage{}
	inputItem.isInputItem()
	var outputPart OutputContentPart = &OutputText{}
	outputPart.isOutputContentPart()
	var outputItem OutputItem = &OutputMessage{}
	outputItem.isOutputItem()
}
