package config

import (
	"errors"
	"net/url"
)

type Geocoding struct {
	Endpoint url.URL
	APIKey   string
}

func loadGeocoding(inputs *Inputs) (*Geocoding, error) {
	if !inputs.Bool("GEOAPIFY_ENABLED") {
		return nil, nil
	}
	key := inputs.Get("GEOAPIFY_API_KEY")
	if key == "" {
		return nil, errors.New("GEOAPIFY_API_KEY is required when geocoding is enabled")
	}
	endpoint, err := url.Parse(inputs.String("GEOAPIFY_GEOCODE_REST_ENDPOINT", "https://api.geoapify.com/v1/geocode/search"))
	if err != nil || endpoint.Host == "" || endpoint.Scheme != "https" || endpoint.User != nil {
		return nil, errors.New("GEOAPIFY_GEOCODE_REST_ENDPOINT must be an absolute HTTPS URL without user info")
	}
	return &Geocoding{Endpoint: *endpoint, APIKey: key}, nil
}
