package jobs

import (
	"log/slog"
	"testing"
	"time"
)

type surfPayload struct{ OrderID int64 }

func TestCatalogSurface(t *testing.T) {
	job := Define[surfPayload]("surface.receipt", DefaultQueue("mail"), DefaultMaxAttempts(3))
	Define[surfPayload]("surface.only-enqueued")
	log := slog.New(slog.DiscardHandler)
	w := NewWorker(nil, Config{}, log, nil)
	job.Handle(w, nil, Timeout(time.Minute))
	s := NewScheduler(nil, Config{}, log)
	cron, err := Cron("0 2 * * *", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := Add(s, "nightly", cron, job, surfPayload{}, CatchUp()); err != nil {
		t.Fatal(err)
	}
	if err := Add(s, "often", Every(time.Minute), job, surfPayload{}, CatchUpAll(5), AllowOverlap()); err != nil {
		t.Fatal(err)
	}
	if err := AddBatch(s, "export", Every(time.Hour), func() *Batch { return nil }); err != nil {
		t.Fatal(err)
	}
	c := &catalog{}
	c.set(w, nil)
	c.set(nil, s)
	got := map[string]int{}
	sf := c.Surface()
	for i, j := range sf.Jobs {
		got[j.Name] = i
	}
	r := sf.Jobs[got["surface.receipt"]]
	if r.Payload.Go.Name() != "surfPayload" || r.Queue != "mail" || r.MaxAttempts != 3 || !r.Handled || r.Timeout != time.Minute || len(r.Schedules) != 2 {
		t.Fatalf("receipt: %+v", r)
	}
	if r.Schedules[0].Name != "nightly" || r.Schedules[0].Schedule != "0 2 * * *" || r.Schedules[0].CatchUp != "latest" {
		t.Errorf("cron schedule: %+v", r.Schedules[0])
	}
	if o := r.Schedules[1]; o.Schedule != "every 1m0s" || o.CatchUp != "all (up to 5)" || !o.Overlap {
		t.Errorf("every: %+v", o)
	}
	if e := sf.Jobs[got["surface.only-enqueued"]]; e.Handled {
		t.Errorf("declared, not handled: %+v", e)
	}
	if b := sf.Jobs[got["batch:export"]]; len(b.Schedules) != 1 {
		t.Errorf("a batch schedule: %+v", sf.Jobs)
	}
}
