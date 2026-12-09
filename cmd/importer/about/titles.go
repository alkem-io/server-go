package about

import (
	"bytes"
	"slices"
	"strconv"

	"github.com/google/uuid"
)

// shortenTitles shortens every imported title at once: an overlong title is cut to 128 characters, and a cut
// that collides with another title gets a numbered suffix inside the same limit. It returns the shortened owners.
func shortenTitles(profiles []profile) []uuid.UUID {
	slices.SortFunc(profiles, func(a, b profile) int { return bytes.Compare(a.Owner[:], b.Owner[:]) })
	reserved, candidates := map[string]bool{}, map[string]int{}
	var shortened, collisions []*profile
	for i := range profiles {
		runes := []rune(profiles[i].Title)
		if len(runes) <= 128 {
			reserved[profiles[i].Title] = true
		} else {
			candidates[string(runes[:128])]++
			shortened = append(shortened, &profiles[i])
		}
	}
	ids := make([]uuid.UUID, 0, len(shortened))
	for _, p := range shortened {
		ids = append(ids, p.Owner)
		candidate := string([]rune(p.Title)[:128])
		if !reserved[candidate] && candidates[candidate] == 1 {
			p.Title, reserved[candidate] = candidate, true
		} else {
			collisions = append(collisions, p)
		}
	}
	for _, p := range collisions {
		for number := 1; ; number++ {
			suffix := "#" + strconv.Itoa(number)
			candidate := string([]rune(p.Title)[:128-len(suffix)]) + suffix
			if !reserved[candidate] {
				p.Title, reserved[candidate] = candidate, true
				break
			}
		}
	}
	return ids
}
