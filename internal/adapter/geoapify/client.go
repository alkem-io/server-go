package geoapify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/alkem-io/server-go/internal/app"
)

type Client struct {
	Endpoint url.URL
	APIKey   string
	HTTP     *http.Client
}

func (c Client) Geocode(ctx context.Context, city, country string) (*app.Coordinates, error) {
	endpoint := c.Endpoint
	args := endpoint.Query()
	args.Set("country", country)
	if city != "" {
		args.Set("city", city)
	}
	args.Set("format", "json")
	args.Set("limit", "1")
	args.Set("apiKey", c.APIKey)
	endpoint.RawQuery = args.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, errors.New("invalid Geoapify request")
	}
	response, err := c.HTTP.Do(req)
	if err != nil {
		return nil, errors.New("geocoding request to Geoapify failed") // The request URL contains the API key and location.
	}
	defer response.Body.Close() //nolint:errcheck // Read-only request.
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the geocoder returned HTTP status %d", response.StatusCode)
	}
	var result struct {
		Results []struct{ Lat, Lon *float64 }
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&result); err != nil || result.Results == nil {
		return nil, errors.New("invalid Geoapify response")
	}
	if len(result.Results) == 0 {
		return nil, nil
	}
	p := result.Results[0]
	if p.Lat == nil || p.Lon == nil || *p.Lat < -90 || *p.Lat > 90 || *p.Lon < -180 || *p.Lon > 180 {
		return nil, errors.New("invalid Geoapify coordinates")
	}
	return &app.Coordinates{Latitude: *p.Lat, Longitude: *p.Lon}, nil
}
