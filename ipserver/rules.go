package ipserver

import (
	"errors"
	"fmt"
	"slices"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"
	"go.yaml.in/yaml/v4"
)

// Bitmap is a fixed-size set of rule bits. The rule set builds it once at load
// time; every request copies it before pre-match, so one request's failures
// never affect another request.
type Bitmap []uint64

// NewBitmap returns an empty bitmap able to hold size rules.
func NewBitmap(size int) Bitmap {
	return make(Bitmap, (size+63)/64)
}

// Set enables the bit at index.
func (this Bitmap) Set(index int) {
	this[index/64] |= 1 << (index % 64)
}

// Clear disables the bit at index.
func (this Bitmap) Clear(index int) {
	this[index/64] &^= 1 << (index % 64)
}

// Has reports whether the bit at index is enabled.
func (this Bitmap) Has(index int) bool {
	return this[index/64]&(1<<(index%64)) != 0
}

// Clone returns an independent copy of the bitmap.
func (this Bitmap) Clone() Bitmap {
	return slices.Clone(this)
}

func newParsedRules(rules []ParsedRule) *ParsedRules {
	parsed := &ParsedRules{
		Rules: rules,
		base:  NewBitmap(len(rules)),
	}

	for i := range rules {
		if !rules[i].broken {
			parsed.base.Set(i)
		}
	}

	return parsed
}

// NewBitmap returns a fresh, fully enabled copy of the load-time bitmap. Use
// one per request.
func (this *ParsedRules) NewBitmap() Bitmap {
	if this == nil {
		return nil
	}

	return this.base.Clone()
}

// PreMatch evaluates every enabled rule's pre-match expression and clears the
// bit of rules that do not match, so PostMatch can skip them without touching
// the shared rule set. bitmap must come from NewBitmap.
//
// src is the source (client) address; both sides guarantee it is a valid
// IPAddr.
//
// Evaluation errors are collected and the affected rule is skipped, so one
// broken expression does not prevent the remaining rules from matching.
func (this *ParsedRules) PreMatch(bitmap Bitmap, src IPAddr) error {
	if this == nil {
		return nil
	}

	env := RuleEnv{Src: src}
	var errs []error

	for i := range this.Rules {
		if !bitmap.Has(i) {
			continue
		}

		rule := &this.Rules[i]

		matched, err := evalProgram(rule.Pre, env)
		if err != nil {
			bitmap.Clear(i)
		errs = append(errs, fmt.Errorf("geo.rules[%d] %q pre-match: %w", i, rule.Name, err))
			continue
		}

		if !matched {
			bitmap.Clear(i)
		}
	}

	return errors.Join(errs...)
}

// PostMatch evaluates the post-match expressions of the rules still enabled in
// bitmap and calls apply for every match, in config order. The env contains
// both src and dst, so post-match can use the same source (client) checks as
// pre-match plus the target data.
//
// A rule whose post-match fails is skipped; it does not stop later rules. If
// apply is nil, matching is still evaluated but nothing is applied.
func (this *ParsedRules) PostMatch(bitmap Bitmap, src, dst IPAddr, apply func(*ParsedRule) error) error {
	if this == nil {
		return nil
	}

	env := RuleEnv{Src: src, Dst: dst}
	var errs []error

	for i := range this.Rules {
		if !bitmap.Has(i) {
			continue
		}

		rule := &this.Rules[i]

		matched, err := evalProgram(rule.Post, env)
		if err != nil {
		errs = append(errs, fmt.Errorf("geo.rules[%d] %q post-match: %w", i, rule.Name, err))
			continue
		}

		if !matched {
			continue
		}

		if apply != nil {
			if err := apply(rule); err != nil {
				errs = append(errs, fmt.Errorf("geo.rules[%d] %q apply: %w", i, rule.Name, err))
			}
		}
	}

	return errors.Join(errs...)
}

func evalProgram(program *vm.Program, env any) (bool, error) {
	if program == nil {
		return true, nil
	}

	result, err := expr.Run(program, env)
	if err != nil {
		return false, err
	}

	matched, ok := result.(bool)
	if !ok {
		return false, fmt.Errorf("expression returned %T, want bool", result)
	}

	return matched, nil
}

// compileExpr compiles a pre/post-match expression. global is prepended as a
// sequence of let bindings so rules can share constants:
//
//	global: let only_private = true
//	pre-match: only_private && src.IsPrivate()
//
// An empty source means "always match" and yields a nil program. The second
// result is false when compilation fails; the error is recorded in ctx.
func compileExpr(ctx *ParseContext, node *yaml.Node, key, global, source string) (*vm.Program, bool) {
	if source == "" {
		return nil, true
	}

	input := source
	if global != "" {
		input = global + ";\n" + source
	}

	program, err := expr.Compile(input, expr.AsBool())
	if err != nil {
		ctx.Child(key, node).Add(err)
		return nil, false
	}

	return program, true
}

// checkGlobal validates the shared let bindings once, before they are embedded
// into every rule expression.
func checkGlobal(ctx *ParseContext, node *yaml.Node, global string) bool {
	if global == "" {
		return true
	}

	if _, err := expr.Compile(global + ";\ntrue"); err != nil {
		ctx.Child("global", node).Add(err)
		return false
	}

	return true
}
