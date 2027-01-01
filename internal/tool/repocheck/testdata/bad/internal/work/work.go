package work

import (
	"sync"

	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

func Run(hear func(any)) {
	// Someone takes a panic of each of these: none is a finding.
	goroutine.Go(work, hear)
	go func() {
		defer goroutine.Catch(hear)
		work()
	}()
	excused()

	go work()
	var group sync.WaitGroup
	group.Go(work)
	each(group.Go)
}

// excused is in goroutine.allow.
func excused() { go work() }

func each(start func(func())) { start(work) }

func work() {}
