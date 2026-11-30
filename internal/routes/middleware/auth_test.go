package middleware

import (
	"testing"

	"github.com/lescuer97/nutmix/api/cashu"
)

func TestMatchesPatternUsesLiteralAndTrailingWildcard(t *testing.T) {
	tests := []struct {
		path, pattern string
		want          bool
		wantErr       bool
	}{
		{"/v1/mint/bolt11", "/v1/mint/bolt11", true, false},
		{"/v1/mint/bolt11/123", "/v1/mint/bolt11", false, false},
		{"/v1/mint/quote/bolt11", "/v1/mint/*", true, false},
		{"/v1/mint/", "/v1/mint/*", true, false},
		{"/v1Xmint/bolt11", "/v1.mint/*", false, false},
		{"/v1.mint/bolt11", "/v1.mint/*", true, false},
		{"/", "/", true, false},
		{"/", "/*", true, false},
		{"", "", false, true},
		{"not/absolute", "not/absolute", false, true},
		{"/v1/mint/x", "/v1/*/x", false, true},
		{"/v1/mint/x", "/v1/mint/**", false, true},
		{"/v1/mint/x", "^/v1/(mint|melt)/.*", false, true},
		{"/v1/mint/x", "/v1/mint/[a-z]+", false, true},
		{"/v1/mint/x", "/v1/mint/x$", false, true},
	}
	for _, test := range tests {
		got, err := matchesPattern(test.path, test.pattern)
		if (err != nil) != test.wantErr || got != test.want {
			t.Errorf("matchesPattern(%q, %q) = %v, %v; want %v, error=%v", test.path, test.pattern, got, err, test.want, test.wantErr)
		}
		if validationErr := cashu.ValidateAuthEndpointPattern(test.pattern); (validationErr != nil) != (err != nil) {
			t.Errorf("validator and matcher disagree for %q: %v, %v", test.pattern, validationErr, err)
		}
	}
}

func TestMintMatchPattern(t *testing.T) {
	mintRegexPattern := "/v1/mint/*"

	matches, err := matchesPattern("/v1/mint/quote/bolt11", mintRegexPattern)
	if err != nil {
		t.Fatalf("Should not panic")
	}

	if !matches {
		t.Errorf(`This path should have passed. "%s"`, "/v1/mint/quote/bolt11")
	}
	matches, err = matchesPattern("/v1/mint/bolt11", mintRegexPattern)
	if err != nil {
		t.Fatalf("Should not panic")
	}

	if !matches {
		t.Errorf(`This path should have passed. "%s"`, "/v1/mint/bolt11")
	}

	matches, err = matchesPattern("/v1/mint/quote/bolt11/12345", mintRegexPattern)
	if err != nil {
		t.Fatalf("Should not panic")
	}

	if !matches {
		t.Errorf(`This path should have passed. "%s"`, "/v1/mint/quote/bolt11/12345")
	}

	matches, err = matchesPattern("/v1/swap", mintRegexPattern)
	if err != nil {
		t.Fatalf("Should not panic")
	}

	if matches {
		t.Errorf(`This path should have not passed. "%s"`, "/v1/swap")
	}

	matches, err = matchesPattern("/v1/melt/bolt11", mintRegexPattern)
	if err != nil {
		t.Fatalf("Should not panic")
	}

	if matches {
		t.Errorf(`This path should have not passed. "%s"`, "/v1/melt/bolt11")
	}
	matches, err = matchesPattern("/v1/blind/mint", mintRegexPattern)
	if err != nil {
		t.Fatalf("Should not panic")
	}

	if matches {
		t.Errorf(`This path should have not passed. "%s"`, "/v1/blind/mint")
	}

	// change to use non regex
	mintBolt11Patten := "/v1/mint/bolt11"
	matches, err = matchesPattern("/v1/melt/bolt11", mintBolt11Patten)
	if err != nil {
		t.Fatalf("Should not panic")
	}

	if matches {
		t.Errorf(`This path should have not passed. "%s"`, "/v1/melt/bolt11")
	}
	matches, err = matchesPattern("/v1/mint/bolt11", mintBolt11Patten)
	if err != nil {
		t.Fatalf("Should not panic")
	}

	if !matches {
		t.Errorf(`This path should have passed. "%s"`, "/v1/mint/bolt11")
	}

	matches, err = matchesPattern("/v1/mint/quote/bolt11/12345", mintBolt11Patten)
	if err != nil {
		t.Fatalf("Should not panic")
	}

	if matches {
		t.Errorf(`This path should have not passed. "%s"`, "/v1/mint/quote/bolt11/12345")
	}

	matches, err = matchesPattern("/v1/swap", mintBolt11Patten)
	if err != nil {
		t.Fatalf("Should not panic")
	}

	if matches {
		t.Errorf(`This path should have not passed. "%s"`, "/v1/swap")
	}

	matches, err = matchesPattern("/v1/blind/mint", mintBolt11Patten)
	if err != nil {
		t.Fatalf("Should not panic")
	}

	if matches {
		t.Errorf(`This path should have not passed. "%s"`, "/v1/swap")
	}
}

func TestMeltMatchPattern(t *testing.T) {
	meltRegexPattern := "/v1/melt/*"

	matches, err := matchesPattern("/v1/melt/quote/bolt11", meltRegexPattern)
	if err != nil {
		t.Fatalf("Should not panic")
	}

	if !matches {
		t.Errorf(`This path should have passed. "%s"`, "/v1/melt/quote/bolt11")
	}
	matches, err = matchesPattern("/v1/melt/bolt11", meltRegexPattern)
	if err != nil {
		t.Fatalf("Should not panic")
	}

	if !matches {
		t.Errorf(`This path should have passed. "%s"`, "/v1/melt/bolt11")
	}

	matches, err = matchesPattern("/v1/melt/quote/bolt11/12345", meltRegexPattern)
	if err != nil {
		t.Fatalf("Should not panic")
	}

	if !matches {
		t.Errorf(`This path should have passed. "%s"`, "/v1/melt/quote/bolt11/12345")
	}

	matches, err = matchesPattern("/v1/swap", meltRegexPattern)
	if err != nil {
		t.Fatalf("Should not panic")
	}

	if matches {
		t.Errorf(`This path should have not passed. "%s"`, "/v1/swap")
	}

	matches, err = matchesPattern("/v1/mint/bolt11", meltRegexPattern)
	if err != nil {
		t.Fatalf("Should not panic")
	}

	if matches {
		t.Errorf(`This path should have not passed. "%s"`, "/v1/mint/bolt11")
	}
	matches, err = matchesPattern("/v1/blind/melt", meltRegexPattern)
	if err != nil {
		t.Fatalf("Should not panic")
	}

	if matches {
		t.Errorf(`This path should have not passed. "%s"`, "/v1/blind/mint")
	}

	// change to use non regex
	mintBolt11Patten := "/v1/melt/bolt11"
	matches, err = matchesPattern("/v1/mint/bolt11", mintBolt11Patten)
	if err != nil {
		t.Fatalf("Should not panic")
	}

	if matches {
		t.Errorf(`This path should have not passed. "%s"`, "/v1/mint/bolt11")
	}
	matches, err = matchesPattern("/v1/melt/bolt11", mintBolt11Patten)
	if err != nil {
		t.Fatalf("Should not panic")
	}

	if !matches {
		t.Errorf(`This path should have passed. "%s"`, "/v1/melt/bolt11")
	}

	matches, err = matchesPattern("/v1/melt/quote/bolt11/12345", mintBolt11Patten)
	if err != nil {
		t.Fatalf("Should not panic")
	}

	if matches {
		t.Errorf(`This path should have not passed. "%s"`, "/v1/melt/quote/bolt11/12345")
	}

	matches, err = matchesPattern("/v1/swap", mintBolt11Patten)
	if err != nil {
		t.Fatalf("Should not panic")
	}

	if matches {
		t.Errorf(`This path should have not passed. "%s"`, "/v1/swap")
	}

	matches, err = matchesPattern("/v1/blind/mint", mintBolt11Patten)
	if err != nil {
		t.Fatalf("Should not panic")
	}

	if matches {
		t.Errorf(`This path should have not passed. "%s"`, "/v1/swap")
	}
}
