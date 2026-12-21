package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// PrivateTaskInput is private_task's input: a create or a comment.
type PrivateTaskInput struct {
	Action      string   `json:"action" jsonschema:"create or comment"`
	Project     string   `json:"project,omitempty" jsonschema:"create: the project whose private tracker gets the task, owner/repo"`
	Title       string   `json:"title,omitempty" jsonschema:"create: one line, not starting with -"`
	Description string   `json:"description,omitempty" jsonschema:"create: the task's body"`
	Type        string   `json:"type,omitempty" jsonschema:"create: bw's task type, such as task, bug, feature or epic; bw's default when absent"`
	Priority    *int     `json:"priority,omitempty" jsonschema:"create: 0 (most urgent) to 4; bw's default when absent"`
	Labels      []string `json:"labels,omitempty" jsonschema:"create: labels to add; needs-triage is always added"`
	Ref         string   `json:"ref,omitempty" jsonschema:"comment: the task, beadwork:owner/repo/<task>"`
	Text        string   `json:"text,omitempty" jsonschema:"comment: the comment, not starting with -"`
}

// PrivateTaskOutput is private_task's result.
type PrivateTaskOutput struct {
	Ref      string   `json:"ref" jsonschema:"the task's link, beadwork:owner/repo/<task>"`
	Created  bool     `json:"created" jsonschema:"the task is new"`
	Warnings []string `json:"warnings,omitempty" jsonschema:"one line each failed bw sync: the write landed locally but may not have reached the private remote; none when all is well"`
}

// privateTask creates a task on a project's private tracker, or comments on one (ADR 0017).
// bw runs in the project's main checkout, which a fresh jj workspace cannot stand in for, and
// syncs after the write.
func (d Deps) privateTask(ctx context.Context, in PrivateTaskInput) (PrivateTaskOutput, error) {
	switch in.Action {
	case "create":
		if in.Ref != "" || in.Text != "" {
			return PrivateTaskOutput{}, errors.New("private_task create: ref and text are for comment")
		}
		if err := d.needPrivate(in.Project); err != nil {
			return PrivateTaskOutput{}, err
		}
		ref, err := d.Beadwork.Create(ctx, in.Project, tracker.NewTask{Title: in.Title, Description: in.Description,
			Type: in.Type, Priority: in.Priority, Labels: in.Labels})
		if err != nil {
			return PrivateTaskOutput{}, fmt.Errorf("private_task create: %w", err)
		}
		return PrivateTaskOutput{Ref: ref.URL(), Created: true, Warnings: d.Beadwork.Warnings()}, nil
	case "comment":
		if in.Project != "" || in.Title != "" || in.Description != "" || in.Type != "" || in.Priority != nil || len(in.Labels) > 0 {
			return PrivateTaskOutput{}, errors.New("private_task comment: only ref and text are for comment")
		}
		ref, err := tracker.ParseRef(in.Ref, "")
		if err != nil || !ref.Beadwork() {
			return PrivateTaskOutput{}, fmt.Errorf("private_task comment: ref %q: want beadwork:owner/repo/<task>", in.Ref)
		}
		if strings.TrimSpace(in.Text) == "" || strings.HasPrefix(in.Text, "-") {
			return PrivateTaskOutput{}, errors.New("private_task comment: text: want a comment that does not start with `-`, which bw reads as a flag")
		}
		if err := d.needPrivate(ref.Repo); err != nil {
			return PrivateTaskOutput{}, err
		}
		if err := d.Beadwork.Comment(ctx, ref, in.Text); err != nil {
			return PrivateTaskOutput{}, fmt.Errorf("private_task comment: %w", err)
		}
		return PrivateTaskOutput{Ref: ref.URL(), Warnings: d.Beadwork.Warnings()}, nil
	}
	return PrivateTaskOutput{}, fmt.Errorf("private_task action %q: want create or comment", in.Action)
}

// needPrivate refuses a project with no private tracker, naming the config that makes one.
func (d Deps) needPrivate(project string) error {
	if !tracker.ValidRepo(project) {
		return fmt.Errorf("private_task: project %q: want owner/repo", project)
	}
	if d.Config.Projects.Project(project).Private == nil || d.Beadwork == nil {
		return fmt.Errorf("private_task: %s has no private tracker: set `private = { remote = \"<remote>\" }` in its [projects.%q] table (ADR 0017)", project, project)
	}
	return nil
}
