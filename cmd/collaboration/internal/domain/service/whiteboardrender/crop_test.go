package whiteboardrender

import "testing"

func TestCropViewportInvertsExportScaleAndPadding(t *testing.T) {
	for _, test := range []struct {
		name          string
		width, height int
		selection     Crop
		want          Crop
		valid         bool
	}{
		{"horizontal padding", 520, 220, Crop{35, 30, 150, 60}, Crop{110, -10, 150, 60}, true},
		{"small board scaled five times", 100, 40, Crop{100, 50, 250, 100}, Crop{110, -30, 50, 20}, true},
		{"vertical padding", 600, 220, Crop{25, 30, 150, 60}, Crop{115, -20, 150, 60}, true},
		{"edge of padded canvas", 520, 220, Crop{400, 160, 150, 60}, Crop{475, 120, 150, 60}, true},
		{"past the edge", 520, 220, Crop{401, 160, 150, 60}, Crop{}, false},
		{"near target aspect ratio", 520, 220, Crop{35, 30, 150.5, 60}, Crop{110, -10, 150.5, 60}, true},
		{"wrong aspect ratio", 520, 220, Crop{35, 30, 151, 60}, Crop{}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, valid := cropViewport(&test.selection, 90, -40, test.width, test.height)
			if valid != test.valid || got != test.want {
				t.Fatalf("crop = %+v, valid %v; want %+v, valid %v", got, valid, test.want, test.valid)
			}
		})
	}
}
