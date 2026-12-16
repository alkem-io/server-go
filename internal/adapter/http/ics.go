package http

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

const CalendarICSRoute = "/calendar/event/{id}/ics"

func CalendarICS(boot *app.BootService, logger *zap.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		id, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if app.ActorFrom(r.Context()).Anonymous {
			http.Redirect(w, r, "/login?returnUrl="+url.QueryEscape(app.CalendarICSPath(id)), http.StatusFound)
			return
		}
		calendar, stamp, err := boot.CalendarDownload(r.Context(), id)
		switch {
		case errors.Is(err, domain.ErrNotFound):
			http.NotFound(w, r)
		case err != nil:
			logger.Warn("calendar download failed", zap.Error(err))
			http.Error(w, "calendar_unavailable", http.StatusInternalServerError)
		default:
			w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
			w.Header().Set("Content-Disposition", "attachment; filename=\""+id.String()+".ics\"")
			_, _ = w.Write([]byte(calendarFile(calendar, stamp, id)))
		}
	})
}

var calendarText = strings.NewReplacer("\\", "\\\\", "\r\n", "\\n", "\r", "\\n", "\n", "\\n", ",", "\\,", ";", "\\;")

func calendarFile(event app.CalendarEvent, stamp time.Time, id uuid.UUID) string {
	const utc = "20060102T150405Z"
	start, end := "DTSTART:"+event.Start.UTC().Format(utc), "DTEND:"+event.End.UTC().Format(utc)
	if event.AllDay {
		start = "DTSTART;VALUE=DATE:" + event.Start.Format("20060102")
		end = "DTEND;VALUE=DATE:" + event.End.AddDate(0, 0, 1).Format("20060102")
	} else if !event.End.After(event.Start) {
		end = ""
	}
	location := ""
	if event.Location != "" {
		location = "LOCATION:" + calendarText.Replace(event.Location)
	}
	lines := []string{"BEGIN:VCALENDAR", "PRODID:-//Alkemio//Calendar//EN", "VERSION:2.0", "BEGIN:VEVENT",
		"UID:" + id.String(), "DTSTAMP:" + stamp.UTC().Format(utc), start, end,
		"SUMMARY:" + calendarText.Replace(event.Title), "DESCRIPTION:" + calendarText.Replace(event.Description), location,
		"END:VEVENT", "END:VCALENDAR"}
	var out strings.Builder
	for _, line := range lines {
		if line != "" {
			writeCalendarLine(&out, line)
		}
	}
	return out.String()
}

// RFC 5545 continuation lines start with a space and may not split a UTF-8 character.
func writeCalendarLine(out *strings.Builder, line string) {
	for len(line) > 75 {
		edge := 75
		for !utf8.RuneStart(line[edge]) {
			edge--
		}
		out.WriteString(line[:edge])
		out.WriteString("\r\n")
		line = " " + line[edge:]
	}
	out.WriteString(line)
	out.WriteString("\r\n")
}
