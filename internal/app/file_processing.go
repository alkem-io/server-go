package app

import "time"

type FileProcessing struct {
	NormalizeImageMIMEs []string          `json:"normalize_image_mimes"`
	OOXMLDirectories    map[string]string `json:"ooxml_directories"`
	StageDeadline       string            `json:"stage_deadline"`
	StageClock          string            `json:"stage_clock"`
	StageCleanup        string            `json:"stage_cleanup"`
}

type FileCachePolicy struct {
	MaxResidence      time.Duration
	ReconcileInterval time.Duration
}
