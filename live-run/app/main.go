// Command app serves three tables through GoFr's default REST handlers, for the live run of
// https://github.com/gofr-dev/gofr/pull/4802. The workflow builds it once against the code before the
// change and once against the pull request.
package main

import "gofr.dev/pkg/gofr"

type healthy struct {
	ID   int
	Name string
}

func (*healthy) TableName() string { return "healthy_orders" }
func (*healthy) RestPath() string  { return "healthy" }

// broken reads a view that fails at row 1500 of 2000.
type broken struct {
	ID   int
	Name string
}

func (*broken) TableName() string { return "broken_orders" }
func (*broken) RestPath() string  { return "broken" }

type empty struct {
	ID   int
	Name string
}

func (*empty) TableName() string { return "empty_orders" }
func (*empty) RestPath() string  { return "empty" }

func main() {
	app := gofr.New()

	for _, entity := range []any{&healthy{}, &broken{}, &empty{}} {
		if err := app.AddRESTHandlers(entity); err != nil {
			app.Logger().Fatalf("could not add the handlers: %v", err)
		}
	}

	app.Run()
}
