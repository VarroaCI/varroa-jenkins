package strictjson

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode"
)

const (
	longS  = "\u017f" // folds to s
	kelvin = "\u212a" // folds to k
)

type target struct {
	Cluster string          `json:"cluster"`
	Kind    string          `json:"kind,omitempty"`
	Params  json.RawMessage `json:"params"`
	Plain   string
	Skipped string `json:"-"`
	hidden  string
}

func TestDecodeRefusesASecondSpellingOfAField(t *testing.T) {
	cases := []struct {
		name string
		body string
		want error
	}{
		{"exact keys", `{"cluster":"a","kind":"b"}`, nil},
		{"empty object", `{}`, nil},
		{"unknown key", `{"cluster":"a","other":1,"other":2}`, nil},
		{"delimiter is not folded", `{"cluster":"a","clu_ster":"x","clu-ster":"y"}`, nil},
		{"nested object", `{"cluster":"a","params":{"cluster":"x","clu` + longS + `ter":"y","CLUSTER":"z"}}`, nil},
		{"nested object in a list", `{"cluster":"a","params":[{"` + kelvin + `ind":"x"}]}`, nil},
		{"upper case key", `{"CLUSTER":"x","cluster":"a"}`, ErrAmbiguousKey},
		{"upper case key alone", `{"Cluster":"x"}`, ErrAmbiguousKey},
		{"long s key", `{"cluster":"a","clu` + longS + `ter":"x"}`, ErrAmbiguousKey},
		{"long s key as an escape", `{"cluster":"a","clu\u017fter":"x"}`, ErrAmbiguousKey},
		{"kelvin key", `{"kind":"a","` + kelvin + `ind":"x"}`, ErrAmbiguousKey},
		{"kelvin key as an escape", `{"kind":"a","\u212aind":"x"}`, ErrAmbiguousKey},
		{"repeated key", `{"cluster":"a","cluster":"a"}`, ErrAmbiguousKey},
		{"repeated key as an escape", `{"cluster":"a","\u0063luster":"a"}`, ErrAmbiguousKey},
		{"key after a nested object", `{"params":{"a":[1,{}]},"Kind":"x"}`, ErrAmbiguousKey},
		{"field with no tag", `{"plain":"x"}`, ErrAmbiguousKey},
		{"null", `null`, ErrNotObject},
		{"list", `[{"cluster":"a"}]`, ErrNotObject},
		{"text", `"cluster"`, ErrNotObject},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out target
			if err := Decode([]byte(tc.body), &out); !errors.Is(err, tc.want) {
				t.Fatalf("Decode = %v, want %v", err, tc.want)
			}
			if tc.want != nil && !reflect.DeepEqual(out, target{}) {
				t.Fatalf("a refused object filled the target: %+v", out)
			}
			if tc.want == nil && strings.Contains(tc.body, `"cluster":"a"`) && out.Cluster != "a" {
				t.Fatalf("cluster = %q, want a", out.Cluster)
			}
		})
	}
}

func TestDecodeRefusesTextThatIsNotOneObject(t *testing.T) {
	for _, body := range []string{``, `{`, `{"cluster"`, `{"cluster":}`, `{"cluster":"a"`, `{"cluster":"a"} {}`, `{"cluster":1}`} {
		var out target
		if err := Decode([]byte(body), &out); !errors.Is(err, ErrMalformed) {
			t.Errorf("Decode(%q) = %v, want %v", body, err, ErrMalformed)
		}
	}
}

// The error of encoding/json holds text of the input for most of these bodies.
func TestErrorsHoldNoTextOfTheInput(t *testing.T) {
	const marker = "7919"
	for name, tc := range map[string]struct {
		body string
		want error
	}{
		"number out of range":      {`{"count":1e` + marker + `}`, ErrMalformed},
		"malformed time":           {`{"at":"` + marker + `"}`, ErrMalformed},
		"text for a number":        {`{"count":"` + marker + `"}`, ErrMalformed},
		"syntax error in a value":  {`{"count":` + marker + `x}`, ErrMalformed},
		"syntax error after a key": {`{"` + marker + `" "a"}`, ErrMalformed},
		"text after the object":    {`{} ` + marker, ErrMalformed},
		"inexact key":              {`{"COUNT":` + marker + `}`, ErrAmbiguousKey},
		"list":                     {`[` + marker + `]`, ErrNotObject},
	} {
		var out struct {
			Count float64   `json:"count"`
			At    time.Time `json:"at"`
		}
		err := Decode([]byte(tc.body), &out)
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: Decode = %v, want %v", name, err, tc.want)
			continue
		}
		if err.Error() != tc.want.Error() || errors.Unwrap(err) != nil {
			t.Errorf("%s: the error %q holds more than the fixed text", name, err)
		}
	}
	for _, body := range []string{`{"` + marker + `" "a"}`, `{"a":` + marker + `x}`} {
		if err := CheckKeys([]byte(body), "count"); !errors.Is(err, ErrMalformed) || strings.Contains(err.Error(), marker) {
			t.Errorf("CheckKeys(%q) = %v, want %v", body, err, ErrMalformed)
		}
	}
}

func TestDecodeRefusesAnUnsupportedTarget(t *testing.T) {
	type embeds struct{ target }
	var m map[string]any
	for _, v := range []any{nil, target{}, &m, &embeds{target{hidden: "x"}}} {
		if err := Decode([]byte(`{}`), v); err == nil {
			t.Errorf("Decode into %T gave no error", v)
		}
	}
}

func TestCheckKeysReadsOnlyTheNamedFields(t *testing.T) {
	body := []byte(`{"Run_id":"a","run_id":"b","kind":"c"}`)
	if err := CheckKeys(body, "kind"); err != nil {
		t.Fatalf("a key outside the named fields is refused: %v", err)
	}
	if err := CheckKeys(body, "kind", "run_id"); !errors.Is(err, ErrAmbiguousKey) {
		t.Fatalf("CheckKeys = %v, want %v", err, ErrAmbiguousKey)
	}
}

// The check is safe only while strings.EqualFold accepts each key that
// encoding/json gives to a field. This test asks the decoder for each character
// that has another case form, against each letter that a field name can hold.
func TestFoldingMatchesTheDecoder(t *testing.T) {
	var fields []reflect.StructField
	for c := 'a'; c <= 'z'; c++ {
		fields = append(fields, reflect.StructField{
			Name: strings.ToUpper(string(c)),
			Type: reflect.TypeFor[bool](),
			Tag:  reflect.StructTag(`json:"` + string(c) + `"`),
		})
	}
	letters := reflect.StructOf(fields)
	matched := map[rune]bool{}
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if unicode.SimpleFold(r) == r {
			continue
		}
		body, err := json.Marshal(map[string]bool{string(r): true})
		if err != nil {
			t.Fatal(err)
		}
		out := reflect.New(letters)
		if err := json.Unmarshal(body, out.Interface()); err != nil {
			t.Fatal(err)
		}
		for i := range fields {
			decoder := out.Elem().Field(i).Bool()
			if folds := strings.EqualFold(string(r), string(rune('a'+i))); folds != decoder {
				t.Errorf("%U and %c: EqualFold = %v, the decoder = %v", r, 'a'+i, folds, decoder)
			}
			matched[r] = matched[r] || decoder
		}
	}
	for _, r := range longS + kelvin {
		if !matched[r] {
			t.Errorf("the decoder gives %U to no letter", r)
		}
	}
}
