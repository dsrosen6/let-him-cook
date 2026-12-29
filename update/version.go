package update

import (
	"cmp"
	"fmt"
	"regexp"
	"strconv"
)

var versionPattern = regexp.MustCompile(`^([0-9]{1,9})\.([0-9]{1,9})\.([0-9]{1,9})$`)

// Compare is cmp.Compare for two versions such as 1.2.3. scripts/release.sh publishes no
// other kind.
func Compare(a, b string) (int, error) {
	inA, inB := versionPattern.FindStringSubmatch(a), versionPattern.FindStringSubmatch(b)
	for text, match := range map[string][]string{a: inA, b: inB} {
		if match == nil {
			return 0, fmt.Errorf("the version %q isn't three numbers, such as 1.2.3", text)
		}
	}
	for i := 1; i <= 3; i++ {
		x, _ := strconv.Atoi(inA[i]) // the pattern has only digits
		y, _ := strconv.Atoi(inB[i])
		if x != y {
			return cmp.Compare(x, y), nil
		}
	}
	return 0, nil
}
