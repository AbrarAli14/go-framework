package rule_test

import (
	"testing"

	"github.com/google/go-cmp/cmp"

	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
)

func TestPasswordRule(t *testing.T) {
	type form struct {
		Password string `json:"password"`
	}

	validate := func(r validation.Rule, password string) map[string][]string {
		t.Helper()
		f := form{Password: password}
		errs, err := validation.Validate(t.Context(), &f, rule.Field(&f.Password, r))
		if err != nil {
			t.Fatalf("Validate(%q) failed: %v", password, err)
		}

		return errorMap(errs)
	}

	t.Run("default requires 8 characters", func(t *testing.T) {
		got := validate(rule.Password, "1234567")
		if diff := cmp.Diff(map[string][]string{
			"password": {"The password field must be at least 8 characters."},
		}, got); diff != "" {
			t.Errorf("short password errors differ (-want +got):\n%s", diff)
		}
		if got := validate(rule.Password, "12345678"); len(got) != 0 {
			t.Errorf("8-char password failed: %v", got)
		}
		if got := validate(rule.Password, "あいうえおかきく"); len(got) != 0 {
			t.Errorf("8-rune Unicode password failed: %v", got)
		}
	})

	t.Run("reports every missed requirement in order", func(t *testing.T) {
		strong := rule.Password.Min(8).Max(16).Letters().MixedCase().Numbers().Symbols()
		got := validate(strong, "___")
		want := map[string][]string{
			"password": {
				"The password field must be at least 8 characters.",
				"The password field must contain at least one uppercase and one lowercase letter.",
				"The password field must contain at least one letter.",
				"The password field must contain at least one number.",
			},
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("multiple password errors differ (-want +got):\n%s", diff)
		}

		if got := validate(strong, "Abcdef1!"); len(got) != 0 {
			t.Errorf("valid strong password failed: %v", got)
		}
		got = validate(strong, "Abcdef1!Abcdef1!X")
		if diff := cmp.Diff(map[string][]string{
			"password": {"The password field must not be greater than 16 characters."},
		}, got); diff != "" {
			t.Errorf("too-long password errors differ (-want +got):\n%s", diff)
		}
	})

	t.Run("unicode classes and spaces count as symbols", func(t *testing.T) {
		strong := rule.Password.Min(4).Letters().MixedCase().Numbers().Symbols()
		if got := validate(strong, "Ää 1"); len(got) != 0 {
			t.Errorf("Unicode password with space failed: %v", got)
		}
		// A newline separates lines, so lowercase on line 1 and uppercase on line 2 don't mix.
		got := validate(rule.Password.Min(3).MixedCase(), "aa\nBB")
		if diff := cmp.Diff(map[string][]string{
			"password": {"The password field must contain at least one uppercase and one lowercase letter."},
		}, got); diff != "" {
			t.Errorf("multiline mixed-case errors differ (-want +got):\n%s", diff)
		}
	})

	t.Run("custom message replaces all failures once", func(t *testing.T) {
		r := rule.Password.Min(12).MixedCase().Numbers().Symbols().Message("Choose a stronger :attribute.")
		got := validate(r, "weak")
		want := map[string][]string{
			"password": {"Choose a stronger password."},
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("custom message errors differ (-want +got):\n%s", diff)
		}
	})

	t.Run("blank value is skipped without Required", func(t *testing.T) {
		if got := validate(rule.Password.Min(12).Symbols(), ""); len(got) != 0 {
			t.Errorf("blank password failed without Required: %v", got)
		}
	})
}
