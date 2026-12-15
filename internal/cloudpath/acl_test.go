package cloudpath

import "testing"

func TestPrivateListing(t *testing.T) {
	const suffix = " 1 svc staff 5 Dec 14 12:00 file\n"
	for _, mode := range []string{"-rw-------", "drwx------", "-r--------@"} {
		if !privateListing(mode + suffix) {
			t.Errorf("rejected private %s", mode)
		}
	}
	for _, listing := range []string{"", "truncated\n", "-rw-------+" + suffix, "-rw-r-----" + suffix, "-rw-------+" + suffix + " 0: group:everyone allow read,readattr\n", "drwx------@" + suffix + " 0: group:everyone allow search\n", "-rw-------" + suffix + "\n"} {
		if privateListing(listing) {
			t.Error("accepted extended or ambiguous permissions")
		}
	}
}
