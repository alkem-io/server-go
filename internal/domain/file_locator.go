package domain

import (
	"net/url"

	"github.com/google/uuid"
)

// ParseFilePathID decodes the identifier segment of a managed file URL.
func ParseFilePathID(segment string) (uuid.UUID, error) {
	decoded, err := url.PathUnescape(segment)
	if err != nil {
		return uuid.Nil, err
	}
	return uuid.Parse(decoded)
}
