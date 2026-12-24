package kind

import (
	"io/fs"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"
)

// A mail client may override a link colour that only a <style> class sets: Gmail showed its link blue on the dark
// button. So every action button carries its white text inline (#365).
func TestNotificationMailButtonsCarryInlineColour(t *testing.T) {
	anchor := regexp.MustCompile(`<a [^>]*class="action-button"[^>]*>`)
	files, err := fs.Glob(notificationMailFiles, "notification_mail/*.html")
	require.NoError(t, err)
	buttons := 0
	for _, name := range files {
		raw, err := fs.ReadFile(notificationMailFiles, name)
		require.NoError(t, err)
		for _, tag := range anchor.FindAllString(string(raw), -1) {
			require.Contains(t, tag, `style="color:#ffffff"`, name)
			buttons++
		}
	}
	require.Positive(t, buttons)
}
