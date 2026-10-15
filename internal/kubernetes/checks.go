package kubernetes

import (
	"context"
	"fmt"
	"strings"
	"time"

	"cel.dev/cel-go/cel"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/containdk/talos-machineconfig-controller/api/v1alpha1"
)

const (
	// celCostLimit bounds the work one evaluation may do, in CEL cost units.
	celCostLimit = 1_000_000
	// celCheckTimeout bounds the evaluation of one check over all its objects.
	celCheckTimeout = 5 * time.Second
	// celInterruptFrequency is how many comprehension iterations run between
	// checks of the context.
	celInterruptFrequency = 100
)

func (k *cluster) RunChecks(ctx context.Context, checks []v1alpha1.HealthCheck) ([]CheckResult, error) {
	env, err := cel.NewEnv(cel.Variable("object", cel.DynType))
	if err != nil {
		return nil, fmt.Errorf("creating CEL environment: %w", err)
	}
	results := make([]CheckResult, 0, len(checks))
	for _, check := range checks {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		results = append(results, k.runCheck(ctx, env, check))
	}
	return results, nil
}

func (k *cluster) runCheck(ctx context.Context, env *cel.Env, check v1alpha1.HealthCheck) CheckResult {
	res := CheckResult{Check: checkName(check)}
	fail := func(format string, args ...any) CheckResult {
		res.Message = fmt.Sprintf(format, args...)
		return res
	}

	ast, iss := env.Compile(check.Expr)
	if iss.Err() != nil {
		return fail("compiling expression: %v", iss.Err())
	}
	prg, err := env.Program(ast,
		cel.CostLimit(celCostLimit),
		cel.InterruptCheckFrequency(celInterruptFrequency),
	)
	if err != nil {
		return fail("building program: %v", err)
	}

	objects, err := k.fetch(ctx, check)
	if err != nil {
		return fail("%v", err)
	}
	if len(objects) == 0 {
		return fail("no object matched")
	}

	evalCtx, cancel := context.WithTimeout(ctx, celCheckTimeout)
	defer cancel()
	for _, obj := range objects {
		id := objectID(obj)
		out, _, err := prg.ContextEval(evalCtx, map[string]any{"object": obj.Object})
		if err != nil {
			return fail("evaluating against %s: %v", id, err)
		}
		passed, ok := out.Value().(bool)
		if !ok {
			return fail("expression returned %s, not bool, for %s", out.Type().TypeName(), id)
		}
		if !passed {
			return fail("expression is false for %s", id)
		}
	}
	res.Passed = true
	res.Message = fmt.Sprintf("expression is true for %d object(s)", len(objects))
	return res
}

func (k *cluster) fetch(ctx context.Context, check v1alpha1.HealthCheck) ([]unstructured.Unstructured, error) {
	gv, err := schema.ParseGroupVersion(check.APIVersion)
	if err != nil {
		return nil, fmt.Errorf("parsing apiVersion: %w", err)
	}
	gvk := gv.WithKind(check.Kind)

	if check.Name != "" {
		var obj unstructured.Unstructured
		obj.SetGroupVersionKind(gvk)
		err := k.c.Get(ctx, client.ObjectKey{Namespace: check.Namespace, Name: check.Name}, &obj)
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("getting object: %w", err)
		}
		return []unstructured.Unstructured{obj}, nil
	}

	var list unstructured.UnstructuredList
	list.SetGroupVersionKind(gv.WithKind(check.Kind + "List"))
	var opts []client.ListOption
	if check.Namespace != "" {
		opts = append(opts, client.InNamespace(check.Namespace))
	}
	if check.LabelSelector != nil {
		sel, err := metav1.LabelSelectorAsSelector(check.LabelSelector)
		if err != nil {
			return nil, fmt.Errorf("parsing labelSelector: %w", err)
		}
		opts = append(opts, client.MatchingLabelsSelector{Selector: sel})
	}
	if err := k.c.List(ctx, &list, opts...); err != nil {
		return nil, fmt.Errorf("listing objects: %w", err)
	}
	return list.Items, nil
}

// checkName is kind/namespace/name for a named object, otherwise
// kind/namespace/selector, leaving out an empty namespace.
func checkName(check v1alpha1.HealthCheck) string {
	parts := []string{check.Kind}
	if check.Namespace != "" {
		parts = append(parts, check.Namespace)
	}
	switch {
	case check.Name != "":
		parts = append(parts, check.Name)
	case check.LabelSelector != nil:
		if sel, err := metav1.LabelSelectorAsSelector(check.LabelSelector); err == nil {
			parts = append(parts, sel.String())
		}
	}
	return strings.Join(parts, "/")
}

func objectID(obj unstructured.Unstructured) string {
	if obj.GetNamespace() == "" {
		return obj.GetName()
	}
	return obj.GetNamespace() + "/" + obj.GetName()
}
