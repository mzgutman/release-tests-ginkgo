package pipelines

import (
	"context"
	"errors"
	"fmt"

	v1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	typed "github.com/tektoncd/pipeline/pkg/client/clientset/versioned/typed/pipeline/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"knative.dev/pkg/apis"
)

var errNestedWatchClosed = errors.New("watch closed before completion")

// WaitNestedPipelineRun consumes the pre-armed watch and relists on closure or
// expiration without extending ctx's deadline. The caller owns the initial watch.
func WaitNestedPipelineRun(ctx context.Context, client typed.PipelineRunInterface, initial watch.Interface, name string) (*v1.PipelineRun, error) {
	run, err := ReadNestedWatch(ctx, initial.ResultChan(), name)
	if !errors.Is(err, errNestedWatchClosed) && !apierrors.IsResourceExpired(err) {
		return run, err
	}
	initial.Stop()

	for {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("resume watch for PipelineRun %s: %w", name, err)
		}
		options := metav1.ListOptions{FieldSelector: "metadata.name=" + name}
		list, err := client.List(ctx, options)
		if err != nil {
			return nil, fmt.Errorf("relist PipelineRun %s: %w", name, err)
		}
		if len(list.Items) == 0 {
			return nil, apierrors.NewNotFound(v1.Resource("pipelineruns"), name)
		}
		run := &list.Items[0]
		if nestedRunComplete(run) {
			return run, nil
		}

		options.ResourceVersion = list.ResourceVersion
		stream, err := client.Watch(ctx, options)
		if apierrors.IsResourceExpired(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("resume watch for PipelineRun %s: %w", name, err)
		}
		run, err = ReadNestedWatch(ctx, stream.ResultChan(), name)
		stream.Stop()
		if !errors.Is(err, errNestedWatchClosed) && !apierrors.IsResourceExpired(err) {
			return run, err
		}
	}
}

func nestedRunComplete(run *v1.PipelineRun) bool {
	condition := run.Status.GetCondition(apis.ConditionSucceeded)
	return condition != nil && (condition.Status == corev1.ConditionTrue || condition.Status == corev1.ConditionFalse)
}
