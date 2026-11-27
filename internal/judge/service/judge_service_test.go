package service

import (
	"context"
	"errors"
	"testing"

	"gorm.io/gorm"

	"gojo/internal/judge/dto"
	"gojo/internal/judge/model"
	problemModel "gojo/internal/problem/model"
)

type judgeRepoStub struct {
	problem    *problemModel.Problem
	problemErr error
	verdicts   []model.JudgeStatus
}

func (r *judgeRepoStub) IsSubmissionPending(context.Context, uint) (bool, error) {
	return len(r.verdicts) == 0, nil
}

func (r *judgeRepoStub) GetProblemWithCases(context.Context, uint) (*problemModel.Problem, error) {
	return r.problem, r.problemErr
}

func (r *judgeRepoStub) UpdateJudgeResult(_ context.Context, _, _, _ uint, status model.JudgeStatus, _, _ int) (bool, error) {
	r.verdicts = append(r.verdicts, status)
	return true, nil
}

func TestProcessRetriesInfrastructureFailures(t *testing.T) {
	outage := errors.New("temporary failure")
	for _, stage := range []string{"problem query", "compiler", "sandbox start", "runner"} {
		t.Run(stage, func(t *testing.T) {
			repo := &judgeRepoStub{problem: &problemModel.Problem{
				TimeLimit: 1000, MemoryLimit: 256,
				TestCases: []problemModel.TestCase{{Input: "1 2", ExpectedOutput: "3"}},
			}}
			if stage == "problem query" {
				repo.problemErr = outage
			}
			failing := true
			svc := NewJudgeService(repo)
			svc.sandbox = sandboxOperations{
				compile: func(context.Context, string, string, uint) (bool, string, error) {
					if failing && stage == "compiler" {
						return false, "", outage
					}
					return true, "", nil
				},
				start: func(context.Context, string, int64, uint) (string, error) {
					if failing && stage == "sandbox start" {
						return "", outage
					}
					return "sandbox", nil
				},
				execute: func(context.Context, string, string, int, int, int) model.JudgeResult {
					if failing && stage == "runner" {
						return model.JudgeResult{Status: model.StatusSystemError, Error: outage}
					}
					return model.JudgeResult{Status: model.StatusAccepted, Output: "3"}
				},
				remove: func(context.Context, string) {},
			}
			ctx := context.Background()
			task := dto.NewJudgeTask(1, 2, 3, "go source")

			if err := svc.Process(ctx, task); !errors.Is(err, outage) {
				t.Fatalf("expected retryable outage, got %v", err)
			}
			if len(repo.verdicts) != 0 {
				t.Fatalf("failed attempt finalized the submission: %v", repo.verdicts)
			}

			failing = false
			repo.problemErr = nil
			if err := svc.Process(ctx, task); err != nil {
				t.Fatalf("retry failed: %v", err)
			}
			if len(repo.verdicts) != 1 || repo.verdicts[0] != model.StatusAccepted {
				t.Fatalf("expected a single AC after retry, got %v", repo.verdicts)
			}
		})
	}
}

func TestProcessFinalizesDefinitiveVerdicts(t *testing.T) {
	for _, tc := range []struct {
		name       string
		problem    *problemModel.Problem
		problemErr error
		want       model.JudgeStatus
	}{
		{name: "missing problem", problemErr: gorm.ErrRecordNotFound, want: model.StatusSystemError},
		{name: "no cases", problem: &problemModel.Problem{TimeLimit: 1000, MemoryLimit: 256}, want: model.StatusSystemError},
		{name: "invalid limits", problem: &problemModel.Problem{
			TimeLimit: -1, MemoryLimit: 256, TestCases: []problemModel.TestCase{{ExpectedOutput: "3"}},
		}, want: model.StatusSystemError},
		{name: "submission compile error", problem: &problemModel.Problem{
			TimeLimit: 1000, MemoryLimit: 256, TestCases: []problemModel.TestCase{{ExpectedOutput: "3"}},
		}, want: model.StatusCompileError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &judgeRepoStub{problem: tc.problem, problemErr: tc.problemErr}
			svc := NewJudgeService(repo)
			svc.sandbox.compile = func(context.Context, string, string, uint) (bool, string, error) {
				if tc.want != model.StatusCompileError {
					t.Fatal("invalid problem reached compiler")
				}
				return false, "invalid Go syntax", nil
			}
			svc.sandbox.start = func(context.Context, string, int64, uint) (string, error) {
				t.Fatal("invalid problem or failed compilation reached runtime")
				return "", nil
			}
			if err := svc.Process(context.Background(), dto.NewJudgeTask(1, 2, 3, "go source")); err != nil {
				t.Fatalf("definitive verdict returned a retryable error: %v", err)
			}
			if len(repo.verdicts) != 1 || repo.verdicts[0] != tc.want {
				t.Fatalf("expected %s, got %v", tc.want, repo.verdicts)
			}
		})
	}
}
