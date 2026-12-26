package indicator

import (
	"math"
	"testing"
)

func TestRSIReferenceValues(t *testing.T) {
	// Worked example published by StockCharts for RSI(14).
	prices := []float64{44.3389, 44.0902, 44.1497, 43.6124, 44.3278, 44.8264, 45.0955, 45.4245, 45.8433, 46.0826, 45.8931, 46.0328, 45.6140, 46.2820, 46.2820, 46.0028, 46.0328}
	got := CalculateRSI(prices, 14)
	want := []float64{70.53, 66.32, 66.55}
	if len(got) != len(want) {
		t.Fatalf("expected %d values, got %d", len(want), len(got))
	}
	for i := range want {
		if math.Abs(got[i]-want[i]) > 0.02 {
			t.Errorf("RSI[%d] = %.2f, want %.2f", i, got[i], want[i])
		}
	}
}

func TestRSIEdgeCases(t *testing.T) {
	if got := CalculateRSI(make([]float64, 14), 14); len(got) != 0 {
		t.Errorf("not enough data must give no values, got %v", got)
	}
	if got := CalculateRSI([]float64{5, 5, 5, 5}, 2); got[0] != 50 {
		t.Errorf("flat market must be neutral, got %v", got)
	}
	if got := CalculateRSI([]float64{1, 2, 3, 4}, 2); got[0] != 100 {
		t.Errorf("only gains must be 100, got %v", got)
	}
}
