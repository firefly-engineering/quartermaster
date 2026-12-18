package tracker

import "testing"

func TestParseTeam(t *testing.T) {
	t.Parallel()
	for s, ok := range map[string]bool{
		"acme/ENG": true, "my-co/E2": true, "ENG": false, "acme/eng": false, "Acme/ENG": false,
		"acme/2E": false, "acme/": false, "/ENG": false, "acme/ENG/x": false, "acme/ENG-1": false, "": false,
	} {
		w, team, err := ParseTeam(s)
		if (err == nil) != ok {
			t.Errorf("ParseTeam(%q) error = %v, want ok=%v", s, err, ok)
		}
		if ok && w+"/"+team != s {
			t.Errorf("ParseTeam(%q) = %q, %q", s, w, team)
		}
	}
}
