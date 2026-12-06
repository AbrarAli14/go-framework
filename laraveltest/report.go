package laraveltest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.laravel.com/internal/fake"
)

// reports records the errors an application reports, in a request or
// outside one, such as in a job or a command.
type reports struct {
	fake.List[error]
}

// around returns a report hook that records each error, then calls hook.
func (r *reports) around(hook func(ctx context.Context, err error)) func(ctx context.Context, err error) {
	return func(ctx context.Context, err error) {
		r.Add(err)
		if hook != nil {
			hook(ctx, err)
		}
	}
}

// AssertReported fails the test unless the application reported an error
// matching target according to [errors.Is], and returns c for chaining. It
// covers errors reported anywhere in the application during the test,
// including inside HTTP requests, commands, and jobs calling laravel.Report:
//
//	client.Attempt(jobs.IndexPost{PostID: post.ID}).AssertSucceeded()
//	client.AssertReported(search.ErrUnavailable)
func (c *Client) AssertReported(target error) *Client {
	c.t.Helper()

	reported := c.reported.All()
	if !slices.ContainsFunc(reported, func(err error) bool { return errors.Is(err, target) }) {
		c.t.Errorf("the application reported %s, want %v among them", describeReports(reported), target)
	}

	return c
}

// AssertNothingReported fails the test if the application reported any error
// during the test, and returns c for chaining.
func (c *Client) AssertNothingReported() *Client {
	c.t.Helper()

	if reported := c.reported.All(); len(reported) > 0 {
		c.t.Errorf("the application reported %s, want none", describeReports(reported))
	}

	return c
}

func describeReports(errs []error) string {
	if len(errs) == 0 {
		return "no errors"
	}

	described := make([]string, len(errs))
	for i, err := range errs {
		described[i] = fmt.Sprintf("%T %q", err, err.Error())
	}

	return strings.Join(described, ", ")
}
