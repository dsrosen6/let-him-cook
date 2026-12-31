package limit

import "testing"

// Git's output arrives in pieces of any size, so a token can be split anywhere.
func TestFinderFindsASplitToken(t *testing.T) {
	t.Parallel()
	const text = "some text, made-up-token, and more"
	for size := 1; size <= len(text); size++ {
		find := &finder{tokens: []string{"made-up-token", "another"}}
		for rest := text; rest != ""; {
			n := min(size, len(rest))
			if _, err := find.Write([]byte(rest[:n])); err != nil {
				t.Fatal(err)
			}
			rest = rest[n:]
		}
		if !find.found {
			t.Errorf("the token wasn't found in pieces of %d bytes", size)
		}
	}
	for _, text := range []string{"made-up-", "toke", "made-up", "-tokn"} {
		find := &finder{tokens: []string{"made-up-token"}}
		if _, err := find.Write([]byte(text)); err != nil || find.found {
			t.Errorf("a token was found in %q (%v)", text, err)
		}
	}
}
