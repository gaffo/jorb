// Command gencharts draws PNG charts of how AIMDRateLimiter, with its default settings, finds the limit of an API that
// doesn't tell it. It uses the same simulation as aimd_scenario_test.go. To run it: cd examples/aimd/gencharts && go run .
package main

import (
	"fmt"
	"image/color"
	"os"
	"path/filepath"
	"time"

	"github.com/gaffo/jorb"
	"gonum.org/v1/plot"
	"gonum.org/v1/plot/plotter"
	"gonum.org/v1/plot/vg"
)

type fakeClock struct {
	t time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Unix(1_700_000_000, 0)}
}

func (c *fakeClock) Now() time.Time { return c.t }

func (c *fakeClock) Add(d time.Duration) { c.t = c.t.Add(d) }

// simulate makes calls to a pretend API that accepts limit calls per second, with small bursts, and rejects the rest.
// The calls go out one after another at the limiter's rate, in the fake clock's time. It returns the rate at the start
// and after each second.
func simulate(clk *fakeClock, lim *jorb.AIMDRateLimiter, limit float64, length time.Duration) []float64 {
	start := clk.Now()
	rates := []float64{lim.Current()}
	tokens := limit / 10
	for {
		wait := 1 / lim.Current()
		clk.Add(time.Duration(wait * float64(time.Second)))
		tokens = min(max(limit/10, 1), tokens+wait*limit)
		for clk.Now().Sub(start) >= time.Duration(len(rates))*time.Second {
			rates = append(rates, lim.Current())
			if len(rates) > int(length.Seconds()) {
				return rates
			}
		}
		if tokens < 1 {
			lim.Backoff()
		} else {
			tokens--
			lim.OnSuccess()
		}
	}
}

// writeChart draws the rate of each second, with the API's limit as a dashed line. A logarithmic y axis shows both a
// very high start and a low limit.
func writeChart(path, title string, rates []float64, limit float64, logY bool) error {
	p := plot.New()
	p.Title.Text = title
	p.X.Label.Text = "minutes"
	p.Y.Label.Text = "calls per second"
	p.Y.Min = 0
	if logY {
		p.Y.Label.Text += " (logarithmic)"
		p.Y.Scale = plot.LogScale{}
		p.Y.Tick.Marker = plot.LogTicks{Prec: -1}
		p.Y.Min = 1
	}
	p.Add(plotter.NewGrid())

	pts := make(plotter.XYs, len(rates))
	for i, r := range rates {
		pts[i] = plotter.XY{X: float64(i) / 60, Y: r}
	}
	line, err := plotter.NewLine(pts)
	if err != nil {
		return err
	}
	line.Color = color.NRGBA{R: 0x22, G: 0x66, B: 0xCC, A: 0xff}
	line.Width = vg.Points(1)

	limitLine, err := plotter.NewLine(plotter.XYs{{X: 0, Y: limit}, {X: pts[len(pts)-1].X, Y: limit}})
	if err != nil {
		return err
	}
	limitLine.Color = color.NRGBA{R: 0xCC, G: 0x44, B: 0x44, A: 0xff}
	limitLine.Dashes = []vg.Length{vg.Points(4), vg.Points(3)}
	limitLine.Width = vg.Points(1)

	p.Add(line, limitLine)
	p.Legend.Add("the limiter's rate", line)
	p.Legend.Add("the API's limit", limitLine)
	p.Legend.Top = logY // where the line isn't
	p.Y.Max *= 1.05
	return p.Save(10*vg.Inch, 4*vg.Inch, path)
}

func defaultChartDir() string {
	wd, err := os.Getwd()
	if err != nil {
		return filepath.Join("examples", "aimd", "charts")
	}
	if filepath.Base(wd) == "gencharts" {
		return filepath.Join(wd, "..", "charts")
	}
	return filepath.Join(wd, "examples", "aimd", "charts")
}

func main() {
	outDir := defaultChartDir()
	if len(os.Args) > 1 {
		outDir = os.Args[1]
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "mkdir: %v\n", err)
		os.Exit(1)
	}

	for _, c := range []struct {
		file, title         string
		limit, initial, max float64
		length              time.Duration
	}{
		{"scenario_high_quota_10k.png", "Limit 10,000 per second, started at 50", 10_000, 50, 15_000, 10 * time.Minute},
		{"scenario_low_quota_10.png", "Limit 10 per second, started at 8,000", 10, 8_000, 20_000, 3 * time.Minute},
		{"scenario_scaled_high_100.png", "Limit 100 per second, started at 20", 100, 20, 500, 5 * time.Minute},
		{"scenario_scaled_low_10.png", "Limit 10 per second, started at 200", 10, 200, 500, 3 * time.Minute},
	} {
		clk := newFakeClock()
		lim := jorb.NewAIMDRateLimiterWithConfig(jorb.AIMDRateLimiterConfig{Initial: c.initial, Min: 1, Max: c.max, Clock: clk})
		path := filepath.Join(outDir, c.file)
		if err := writeChart(path, c.title, simulate(clk, lim, c.limit, c.length), c.limit, c.initial > c.limit); err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			os.Exit(1)
		}
		fmt.Println(path)
	}
}
