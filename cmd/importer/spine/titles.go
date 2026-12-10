package spine

import (
	"bytes"
	"maps"
	"slices"
	"strconv"

	"github.com/google/uuid"
)

// ShortenTitles shortens every imported title at once: an overlong title is cut to 128 characters, and a cut
// that collides with another title gets a numbered suffix inside the same limit. It returns the shortened owners.
func ShortenTitles(titles map[uuid.UUID]string) []uuid.UUID {
	reserved, candidates := map[string]bool{}, map[string]int{}
	var shortened, collisions []uuid.UUID
	for _, id := range slices.SortedFunc(maps.Keys(titles), func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) }) {
		title := []rune(titles[id])
		if len(title) <= 128 {
			reserved[titles[id]] = true
			continue
		}
		candidates[string(title[:128])]++
		shortened = append(shortened, id)
	}
	for _, id := range shortened {
		candidate := string([]rune(titles[id])[:128])
		if !reserved[candidate] && candidates[candidate] == 1 {
			titles[id], reserved[candidate] = candidate, true
		} else {
			collisions = append(collisions, id)
		}
	}
	for _, id := range collisions {
		for number := 1; ; number++ {
			suffix := "#" + strconv.Itoa(number)
			candidate := string([]rune(titles[id])[:128-len(suffix)]) + suffix
			if !reserved[candidate] {
				titles[id], reserved[candidate] = candidate, true
				break
			}
		}
	}
	return shortened
}
