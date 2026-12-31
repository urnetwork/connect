package connect

import (
	"encoding/json"
	"strings"
	"testing"
)

// One id in every spelling that is taken, and texts near them that are not.
func TestParseIdTakesTwoForms(t *testing.T) {
	const digits = "0123456789abcdeffedcba9876543210"
	const dashed = "01234567-89ab-cdef-fedc-ba9876543210"
	want := Id{0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0xfe, 0xdc, 0xba, 0x98, 0x76, 0x54, 0x32, 0x10}
	for _, text := range []string{digits, dashed, strings.ToUpper(digits), strings.ToUpper(dashed), "01234567-89AB-cdef-FEDC-ba9876543210"} {
		if id, err := ParseId(text); err != nil || id != want {
			t.Errorf("%q reads as %s, %v", text, id, err)
		}
		id := Id{}
		if err := json.Unmarshal([]byte(`"`+text+`"`), &id); err != nil || id != want {
			t.Errorf("%q in JSON reads as %s, %v", text, id, err)
		}
	}
	for _, text := range []string{
		"", digits[1:], digits + "0", " " + digits, digits + " ", "{" + digits + "}", "0x" + digits[2:], "g" + digits[1:],
		dashed[1:], dashed + "0", "g" + dashed[1:], strings.ReplaceAll(dashed, "-", "_"), strings.ReplaceAll(dashed, "-", "0"),
		"01234567x89ab-cdef-fedc-ba9876543210", "01234567-89abxcdef-fedc-ba9876543210",
		"01234567-89ab-cdefxfedc-ba9876543210", "01234567-89ab-cdef-fedcxba9876543210",
		"0123456-789ab-cdef-fedc-ba9876543210", "01234567-89ab-cdef-fedcba9876543210", "0123456789abcdef-fedcba9876543210",
	} {
		if id, err := ParseId(text); err == nil {
			t.Errorf("%q reads as %s", text, id)
		}
		encoded, err := json.Marshal(text)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(encoded, new(Id)); err == nil {
			t.Errorf("%q reads in JSON", text)
		}
	}
	for _, src := range []string{
		`null`, `12345678901234567890123456789012345678`, `1234567890123456789012345678901234`,
		`x` + dashed + `x`, `"` + dashed + `x`, `x` + digits + `"`, `"` + digits[:26] + `\u0030"`,
	} {
		id := Id{7}
		if err := id.UnmarshalJSON([]byte(src)); err == nil || id != (Id{7}) {
			t.Errorf("%s reads as %s", src, id)
		}
	}
}

func TestIdOrder(t *testing.T) {
	// ulids are ordered by create time
	// we use this property in the system, where ulids from the same source can be ordered

	a := NewId()
	for range 1024 * 1024 {
		b := NewId()
		AssertEqual(t, a.LessThan(b), true)
		AssertEqual(t, b.LessThan(a), false)
		AssertEqual(t, b.LessThan(b), false)
		AssertEqual(t, b == a, false)
		AssertEqual(t, b == b, true)
		a = b
	}
}

var sinkId Id

func TestNewIdAllocs(t *testing.T) {
	// NewId is on the per-packet hot path (pack message ids); it must not allocate.
	allocs := testing.AllocsPerRun(10000, func() {
		sinkId = NewId()
	})
	if allocs != 0 {
		t.Fatalf("NewId allocates %v per call, want 0", allocs)
	}
}

func TestIdJsonCodec(t *testing.T) {
	type Test struct {
		A Id  `json:"a,omitempty"`
		B *Id `json:"b,omitempty"`
	}

	test1 := &Test{}
	test1.A = NewId()
	b_ := NewId()
	test1.B = &b_

	test1Json, err := json.Marshal(test1)
	AssertEqual(t, err, nil)

	test2 := &Test{}
	err = json.Unmarshal(test1Json, test2)
	AssertEqual(t, err, nil)

	AssertEqual(t, test1.A, test2.A)
	AssertEqual(t, test1.B, test2.B)

	test3 := &Test{}
	test3.A = NewId()

	test3Json, err := json.Marshal(test3)
	AssertEqual(t, err, nil)

	test4 := &Test{}
	err = json.Unmarshal(test3Json, test4)
	AssertEqual(t, err, nil)

	AssertEqual(t, test3.A, test4.A)
	AssertEqual(t, test3.B, nil)
	AssertEqual(t, test3.B, test4.B)
}

func TestIdJsonCodecIsIndependentOfContainerAddressability(t *testing.T) {
	id, err := ParseId("00112233-4455-6677-8899-aabbccddeeff")
	if err != nil {
		t.Fatal(err)
	}
	type record struct {
		Id Id `json:"id"`
	}

	valueJSON, err := json.Marshal(record{Id: id})
	if err != nil {
		t.Fatal(err)
	}
	pointerJSON, err := json.Marshal(&record{Id: id})
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"id":"00112233-4455-6677-8899-aabbccddeeff"}`
	if string(valueJSON) != want || string(pointerJSON) != want {
		t.Fatalf("Id JSON depends on addressability: value=%s pointer=%s want=%s", valueJSON, pointerJSON, want)
	}

	var decoded record
	if err := json.Unmarshal(valueJSON, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Id != id {
		t.Fatalf("Id JSON round trip = %s, want %s", decoded.Id, id)
	}
}
