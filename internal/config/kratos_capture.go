package config

import (
	"fmt"
	"os"
)

type KratosCapture struct {
	DatabaseURL string
}

func LoadKratosCapture() (KratosCapture, error) {
	c := KratosCapture{DatabaseURL: os.Getenv("KRATOS_DATABASE_URL")}
	if c.DatabaseURL == "" {
		return c, fmt.Errorf("KRATOS_DATABASE_URL is required")
	}
	return c, nil
}
