package model

import (
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/99designs/gqlgen/graphql"
)

// Date is the ISO calendar date without a zone: an all-day event's day.
type Date = time.Time

func MarshalDate(day time.Time) graphql.Marshaler {
	return graphql.WriterFunc(func(w io.Writer) {
		_, _ = io.WriteString(w, strconv.Quote(day.Format(time.DateOnly)))
	})
}

func UnmarshalDate(value any) (time.Time, error) {
	raw, ok := value.(string)
	if !ok {
		return time.Time{}, fmt.Errorf("date must be a YYYY-MM-DD string")
	}
	return time.Parse(time.DateOnly, raw)
}
