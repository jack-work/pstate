package pstate

import "testing"

func TestQueryLanguage(t *testing.T) {
	value := MustValue(`{"state":"failed","attempts":3,"owner":"orchard","runs":[{"status":"ok"}],"odd key":"hay needle stack"}`)
	tests := []struct {
		query string
		key   string
		want  bool
	}{
		{``, "jobs/2", true},
		{`key ^= "jobs/" && .state == "failed"`, "jobs/2", true},
		{`key $= "/2" && .attempts >= 3`, "jobs/2", true},
		{`.attempts == 3.0`, "x", true},
		{`.runs[0].status == "ok"`, "x", true},
		{`value["odd key"] *= "needle"`, "x", true},
		{`.owner == "other" || .attempts < 3`, "x", false},
		{`!.missing && !(.state != "failed")`, "x", true},
		{`.missing != null`, "x", false},
		{`.state > 2`, "x", false},
	}
	for _, test := range tests {
		q, err := ParseQuery(test.query)
		if err != nil {
			t.Errorf("%q parse: %v", test.query, err)
			continue
		}
		got, err := q.Match(test.key, value)
		if err != nil {
			t.Fatal(err)
		}
		if got != test.want {
			t.Errorf("%q=%v want %v", test.query, got, test.want)
		}
	}
}

func TestQuerySyntaxErrors(t *testing.T) {
	for _, source := range []string{`.x = 1`, `.x ==`, `.x &&`, `(.x == 1`, `.x[no] == 1`, `unknown == 1`, `.x == 1 trailing`} {
		if _, err := ParseQuery(source); err == nil {
			t.Errorf("accepted %q", source)
		}
	}
}
