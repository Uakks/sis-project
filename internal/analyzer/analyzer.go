package analyzer

import (
	"context"
	"errors"
	"unicode"

	"github.com/Uakks/sis-project/internal/task"
)

// Analyzer allows the service to accept different analyzer implementations,
// including test fakes that can coordinate concurrent worker tests.
type Analyzer interface {
	Analyze(password string) (task.Result, error)
}

// ContextAnalyzer allows the service to interrupt analysis in progress.
type ContextAnalyzer interface {
	Analyzer
	AnalyzeContext(ctx context.Context, password string) (task.Result, error)
}

// PasswordAnalyzer applies a simple five-rule educational scoring model.
// The score is not an estimate of real-world password security.
type PasswordAnalyzer struct{}

func (a PasswordAnalyzer) Analyze(password string) (task.Result, error) {
	return a.AnalyzeContext(context.Background(), password)
}

func (PasswordAnalyzer) AnalyzeContext(ctx context.Context, password string) (task.Result, error) {
	var result task.Result
	hasNonSpace := false
	for _, char := range password {
		if err := ctx.Err(); err != nil {
			return task.Result{}, err
		}
		result.Length++
		if !hasNonSpace && !unicode.IsSpace(char) {
			hasNonSpace = true
		}
		switch {
		case unicode.IsUpper(char):
			result.HasUpper = true
		case unicode.IsLower(char):
			result.HasLower = true
		case unicode.IsDigit(char):
			result.HasDigit = true
		case unicode.IsPunct(char) || unicode.IsSymbol(char):
			result.HasSpecial = true
		}
	}
	if err := ctx.Err(); err != nil {
		return task.Result{}, err
	}
	if !hasNonSpace {
		return task.Result{}, errors.New("password cannot be empty or whitespace-only")
	}

	if result.Length >= 8 {
		result.Score++
	}
	if result.HasUpper {
		result.Score++
	}
	if result.HasLower {
		result.Score++
	}
	if result.HasDigit {
		result.Score++
	}
	if result.HasSpecial {
		result.Score++
	}

	switch {
	case result.Score <= 2:
		result.Strength = "Weak"
	case result.Score <= 4:
		result.Strength = "Medium"
	default:
		result.Strength = "Strong"
	}

	return result, nil
}
