package spec

import "testing"

func TestValidUplinkCheck(t *testing.T) {
	t.Parallel()
	for raw, ok := range map[string]bool{
		UplinkCheck: true, "http://192.0.2.1:8080/ok?x=1": true, "http://[2001:db8::1]/": false, "http://[::ffff:192.0.2.1]:80/": false,
		"https://example.org/": false, "http://": false, "http:///x": false, "http://:80/": false, "example.org": false,
		"http://u:p@example.org/": false, "http://example.org/#x": false,
		"http://example.org/\n[main]": false, "http://example.org/a b": false, "http://example.org/é": false,
		"http://example.org/'; id; '": false, "http://example.org/'": false, "http://example.org/\"": false, `http://example.org/\`: false, "http://example.org/`id`": false,
	} {
		if err := ValidUplinkCheck(raw); (err == nil) != ok {
			t.Errorf("%q: %v, valid wanted %t", raw, err, ok)
		}
	}
	if got := (Uplinks{}).CheckURL(); got != UplinkCheck {
		t.Errorf("no check declared: %q", got)
	}
}
