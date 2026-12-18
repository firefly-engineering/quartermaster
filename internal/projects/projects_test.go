package projects

import "testing"

func TestExpand(t *testing.T) {
	for _, tc := range []struct {
		p, home, want string
		err           bool
	}{
		{"", "/h", "", false},
		{"~", "/h", "/h", false},
		{"~/src", "/h", "/h/src", false},
		{"~/src", "", "", true},
		{"/abs", "", "/abs", false},
		{"rel", "/h", "", true},
	} {
		got, err := Expand(tc.p, tc.home)
		if got != tc.want || (err != nil) != tc.err {
			t.Errorf("Expand(%q, %q) = %q, %v", tc.p, tc.home, got, err)
		}
	}
}

func TestCheckout(t *testing.T) {
	if got := Checkout("/r", "o/n"); got != "/r/o/n" {
		t.Errorf("Checkout = %q", got)
	}
	if Checkout("", "o/n") != "" || Checkout("/r", "bad") != "" {
		t.Error("an unset root or a bad repo has no checkout")
	}
}
