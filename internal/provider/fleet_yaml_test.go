package provider

import (
	"crypto/sha256"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestFleetYAMLCanonicalizeEquivalentDocuments(t *testing.T) {
	t.Parallel()

	left, err := canonicalizeValuesDocument([]byte(`# source order and scalar spelling are not retained
z: TRUE
a:
  y: 01
  x: 1.500
list: [null, text, 0x10]
`))
	checkFleetYAMLNoError(t, err)
	right, err := canonicalizeValuesDocument([]byte(`list:
  - ~
  - text
  - 16
a: {x: 1.5, y: 1}
z: true
`))
	checkFleetYAMLNoError(t, err)

	expected := "a:\n  x: 1.5\n  \"y\": 1\nlist:\n  - null\n  - text\n  - 16\nz: true\n"
	checkFleetYAMLEqual(t, expected, string(left.YAML))
	checkFleetYAMLEqual(t, left, right)
}

func TestFleetYAMLCanonicalizeSortsEveryMappingAndIsIdempotent(t *testing.T) {
	t.Parallel()

	first, err := canonicalizeValuesDocument([]byte(`outer:
  z: [{d: 4, c: 3}]
  a: {b: 2, a: 1}
root: value
`))
	checkFleetYAMLNoError(t, err)
	second, err := canonicalizeValuesDocument(first.YAML)
	checkFleetYAMLNoError(t, err)

	checkFleetYAMLEqual(t, "outer:\n  a:\n    a: 1\n    b: 2\n  z:\n    - c: 3\n      d: 4\nroot: value\n", string(first.YAML))
	checkFleetYAMLEqual(t, first, second)
}

func TestFleetYAMLCanonicalizeFingerprintsExactBytes(t *testing.T) {
	t.Parallel()

	document, err := canonicalizeValuesDocument([]byte("answer: 42\n"))
	checkFleetYAMLNoError(t, err)

	digest := sha256.Sum256(document.YAML)
	checkFleetYAMLEqual(t, fmt.Sprintf("sha256:%x", digest), document.Fingerprint)
	checkFleetYAMLEqual(t, "sha256:1f3c4ea1abdc49fd2dc7cb3f4a68ea183a6d6bae10e2267b3f8b762e07087b5e", document.Fingerprint)
}

func TestFleetYAMLCanonicalizeRetainsJSONCompatibleTypes(t *testing.T) {
	t.Parallel()

	document, err := canonicalizeValuesDocument([]byte(`values:
  bool: false
  float: 2.0
  int: -2
  list: [one, 1, true, null]
  map: {key: value}
  string: "false"
`))
	checkFleetYAMLNoError(t, err)

	checkFleetYAMLEqual(t, `values:
  bool: false
  float: 2.0
  int: -2
  list:
    - one
    - 1
    - true
    - null
  map:
    key: value
  string: "false"
`, string(document.YAML))
}

func TestFleetYAMLCanonicalizeQuotesYAML11AmbiguousStrings(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		input string
		want  string
	}{
		"old boolean value": {
			input: "enabled: yes\n",
			want:  "enabled: \"yes\"\n",
		},
		"old boolean key": {
			input: "n: null\n",
			want:  "\"n\": null\n",
		},
		"old booleans in list": {
			input: "flags: [y, Yes, ON, n, No, OFF]\n",
			want:  "flags:\n  - \"y\"\n  - \"Yes\"\n  - \"ON\"\n  - \"n\"\n  - \"No\"\n  - \"OFF\"\n",
		},
		"base 60 string": {
			input: "duration: 1:30\n",
			want:  "duration: \"1:30\"\n",
		},
	}

	for name, test := range tests {
		name, test := name, test
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			document, err := canonicalizeValuesDocument([]byte(test.input))
			checkFleetYAMLNoError(t, err)
			checkFleetYAMLEqual(t, test.want, string(document.YAML))

			recanonicalized, err := canonicalizeValuesDocument(document.YAML)
			checkFleetYAMLNoError(t, err)
			checkFleetYAMLEqual(t, document, recanonicalized)
		})
	}
}

func TestFleetYAMLCanonicalizeNormalizesStringFormsAndLineEndings(t *testing.T) {
	t.Parallel()

	document, err := canonicalizeValuesDocument([]byte("\xef\xbb\xbfstrings:\r\n  empty: \"\"\r\n  multiline: |\r\n    first\r\n    second\r\n  \"null\": \"null\"\r\n  numeric: \"123\"\r\nkeys: {\"\": empty, \"123\": numeric, \"null\": null}\r\n"))
	checkFleetYAMLNoError(t, err)

	checkFleetYAMLEqual(t, `keys:
  "": empty
  "123": numeric
  "null": null
strings:
  empty: ""
  multiline: |
    first
    second
  "null": "null"
  numeric: "123"
`, string(document.YAML))
}

func TestFleetYAMLCanonicalizeRejectsIntegerOverflow(t *testing.T) {
	t.Parallel()

	for name, input := range map[string]string{
		"positive": "value: 18446744073709551616\n",
		"negative": "value: -9223372036854775809\n",
	} {
		name, input := name, input
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := canonicalizeValuesDocument([]byte(input))
			checkFleetYAMLError(t, err)
			checkFleetYAMLContains(t, err.Error(), "integer is outside the supported range")
			checkFleetYAMLDoesNotContain(t, err.Error(), strings.TrimSpace(strings.TrimPrefix(input, "value:")))
		})
	}
}

func TestFleetYAMLCanonicalizeAcceptsExplicitFiniteFloatWithIntegerSpelling(t *testing.T) {
	t.Parallel()

	document, err := canonicalizeValuesDocument([]byte("value: !!float 1\n"))
	checkFleetYAMLNoError(t, err)
	checkFleetYAMLEqual(t, "value: 1.0\n", string(document.YAML))
}

func TestFleetYAMLCanonicalizeRejectsUnsupportedYAML(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"empty input":          "",
		"empty mapping":        "{}\n",
		"scalar root":          "value\n",
		"sequence root":        "- value\n",
		"multiple documents":   "a: 1\n---\nb: 2\n",
		"duplicate root key":   "a: 1\na: 2\n",
		"duplicate nested key": "a:\n  b: 1\n  b: 2\n",
		"anchor":               "a: &shared {b: 1}\n",
		"alias":                "a: &shared {b: 1}\nc: *shared\n",
		"merge key":            "c: {<<: {b: 1}}\n",
		"custom tag":           "a: !private SENTINEL_SECRET\n",
		"non-string key":       "1: value\n",
		"timestamp":            "a: 2026-09-02T12:34:56Z\n",
		"binary":               "a: !!binary c2VjcmV0\n",
		"positive infinity":    "a: .inf\n",
		"negative infinity":    "a: -.Inf\n",
		"not a number":         "a: .nan\n",
	}

	for name, input := range tests {
		name, input := name, input
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := canonicalizeValuesDocument([]byte(input))
			checkFleetYAMLError(t, err)
			checkFleetYAMLDoesNotContain(t, err.Error(), "SENTINEL_SECRET")
		})
	}
}

func TestFleetYAMLCanonicalizeUnsupportedScalarErrorsAreActionable(t *testing.T) {
	t.Parallel()

	for name, input := range map[string]string{
		"timestamp": "value: 2026-09-02T12:34:56Z\n",
		"binary":    "value: !!binary c2VjcmV0\n",
	} {
		name, input := name, input
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := canonicalizeValuesDocument([]byte(input))
			checkFleetYAMLError(t, err)
			checkFleetYAMLContains(t, err.Error(), "quote the value to preserve it as a string")
		})
	}
}

func TestFleetYAMLCanonicalizeErrorsDoNotExposeMalformedInput(t *testing.T) {
	t.Parallel()

	_, err := canonicalizeValuesDocument([]byte("secret: [SENTINEL_SECRET\n"))
	checkFleetYAMLError(t, err)
	checkFleetYAMLDoesNotContain(t, err.Error(), "SENTINEL_SECRET")
	if !strings.HasPrefix(err.Error(), "invalid YAML") {
		t.Errorf("unexpected YAML error: %v", err)
	}
}

func TestFleetYAMLDocumentType(t *testing.T) {
	ctx := t.Context()
	documentType := fleetYAMLDocumentType{}
	if documentType.Equal(basetypes.StringType{}) || !documentType.Equal(fleetYAMLDocumentType{}) {
		t.Fatal("custom document type equality should require the same type")
	}
	for _, value := range []basetypes.StringValue{
		basetypes.NewStringValue("replicas: 2"),
		basetypes.NewStringNull(),
		basetypes.NewStringUnknown(),
	} {
		custom, diags := documentType.ValueFromString(ctx, value)
		if diags.HasError() || !custom.Type(ctx).Equal(documentType) {
			t.Fatalf("unexpected value from string type: %T, %v", custom, diags)
		}
		wire, err := value.ToTerraformValue(ctx)
		checkFleetYAMLNoError(t, err)
		roundTrip, err := documentType.ValueFromTerraform(ctx, wire)
		checkFleetYAMLNoError(t, err)
		if !custom.Equal(roundTrip) || custom.Equal(value) {
			t.Fatal("Terraform round-trip did not preserve the custom value")
		}
	}
	_, err := documentType.ValueFromTerraform(ctx, tftypes.NewValue(tftypes.Bool, true))
	checkFleetYAMLError(t, err)
}

func TestFleetYAMLDocumentSemanticEquals(t *testing.T) {
	for _, test := range []struct {
		name, left, right string
		equal             bool
	}{
		{"formatting", "# comment\nenabled: TRUE\nz: ~\na: 0x10", "a: 16\nenabled: true\nz: null", true},
		{"scalar type", "replicas: 2", "replicas: '2'", false},
		{"list order", "sequence: [a, b]", "sequence: [b, a]", false},
		{"list type", "sequence: [1]", "sequence: [1.0]", false},
		{"fallback exact", "invalid: [", "invalid: [", true},
		{"fallback different", "invalid: [", "invalid: ]", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			left := fleetYAMLDocumentValue{StringValue: basetypes.NewStringValue(test.left)}
			right := fleetYAMLDocumentValue{StringValue: basetypes.NewStringValue(test.right)}
			got, diags := left.StringSemanticEquals(t.Context(), right)
			if diags.HasError() || got != test.equal {
				t.Fatalf("semantic comparison = %v, %v; want %v", got, diags, test.equal)
			}
		})
	}
	null := fleetYAMLDocumentValue{StringValue: basetypes.NewStringNull()}
	unknown := fleetYAMLDocumentValue{StringValue: basetypes.NewStringUnknown()}
	if equal, diags := null.StringSemanticEquals(t.Context(), unknown); equal || diags.HasError() {
		t.Fatalf("null compared with unknown: %v, %v", equal, diags)
	}
	if equal, diags := null.StringSemanticEquals(t.Context(), basetypes.NewStringNull()); equal || !diags.HasError() {
		t.Fatalf("comparison with a different type: %v, %v", equal, diags)
	}
}

func TestFleetYAMLDocumentValueStringRedacts(t *testing.T) {
	t.Parallel()

	checkFleetYAMLEqual(t, "<null>", fleetYAMLDocumentValue{StringValue: basetypes.NewStringNull()}.String())
	checkFleetYAMLEqual(t, "<unknown>", fleetYAMLDocumentValue{StringValue: basetypes.NewStringUnknown()}.String())
	got := fleetYAMLDocumentValue{StringValue: basetypes.NewStringValue("secret: SENTINEL_SECRET\n")}.String()
	checkFleetYAMLEqual(t, "<sensitive>", got)
	checkFleetYAMLDoesNotContain(t, got, "SENTINEL_SECRET")
}

func TestFleetYAMLCanonicalizeRejectsNonRoundTrippableAndControlChars(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"newline only":           "a: \"\\n\"\n",
		"leading empty line":     "a: \"\\nSENTINEL_SECRET\"\n",
		"leading tab multiline":  "a: \"\\tSENTINEL_SECRET\\nline2\"\n",
		"merge key string value": "a: \"<<\"\n",
		"NEL in value":           "a: \"SENTINEL_SECRET\\u0085\"\n",
		"NEL escape in value":    "a: \"SENTINEL_SECRET\\N\"\n",
		"DEL in value":           "a: \"SENTINEL_SECRET\\x7f\"\n",
		"C1 in value":            "a: \"SENTINEL_SECRET\\u0080\"\n",
		"C1 high in value":       "a: \"SENTINEL_SECRET\\u009f\"\n",
		"U+FFFE in value":        "a: \"SENTINEL_SECRET\\ufffe\"\n",
		"U+FFFF in value":        "a: \"SENTINEL_SECRET\\uffff\"\n",
		"NEL in key":             "\"SENTINEL_SECRET\\u0085\": 1\n",
		"DEL in key":             "\"SENTINEL_SECRET\\x7f\": 1\n",
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := canonicalizeValuesDocument([]byte(input))
			checkFleetYAMLError(t, err)
			checkFleetYAMLDoesNotContain(t, err.Error(), "SENTINEL_SECRET")
		})
	}
}

func checkFleetYAMLNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func checkFleetYAMLError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected a YAML error")
	}
}

func checkFleetYAMLEqual(t *testing.T, want, got any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v, want %#v", got, want)
	}
}

func checkFleetYAMLContains(t *testing.T, got, text string) {
	t.Helper()
	if !strings.Contains(got, text) {
		t.Errorf("%q does not contain %q", got, text)
	}
}

func checkFleetYAMLDoesNotContain(t *testing.T, got, text string) {
	t.Helper()
	if strings.Contains(got, text) {
		t.Errorf("YAML diagnostic contains unexpected text %q", text)
	}
}
