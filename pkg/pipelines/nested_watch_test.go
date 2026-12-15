package pipelines

import (
	"context"
	"errors"
	"testing"
	"time"

	v1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	"github.com/tektoncd/pipeline/pkg/client/clientset/versioned/fake"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	ktesting "k8s.io/client-go/testing"
	"knative.dev/pkg/apis"
)

func TestWaitNestedPipelineRunRecoversInterruptedWatch(t *testing.T) {
	for _, scenario := range []string{"closed-after-completion", "expired-before-completion"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			parent := &v1.PipelineRun{ObjectMeta: metav1.ObjectMeta{Name: "parent", Namespace: "test"}}
			terminal := parent.DeepCopy()
			terminal.Status.SetConditions([]apis.Condition{{Type: apis.ConditionSucceeded, Status: corev1.ConditionFalse}})
			initial := watch.NewRaceFreeFake()
			defer initial.Stop()
			snapshot := terminal
			if scenario == "closed-after-completion" {
				initial.Stop()
			} else {
				snapshot = parent
				initial.Error(&metav1.Status{Status: metav1.StatusFailure, Reason: metav1.StatusReasonExpired, Code: 410})
			}

			client := fake.NewSimpleClientset()
			version := "42"
			client.PrependReactor("list", "pipelineruns", func(action ktesting.Action) (bool, runtime.Object, error) {
				if fields := action.(ktesting.ListAction).GetListRestrictions().Fields; fields.String() != "metadata.name=parent" {
					t.Fatalf("relist must select the named PipelineRun, got %s", fields)
				}
				return true, &v1.PipelineRunList{
					ListMeta: metav1.ListMeta{ResourceVersion: version},
					Items:    []v1.PipelineRun{*snapshot},
				}, nil
			})
			client.PrependWatchReactor("pipelineruns", func(action ktesting.Action) (bool, watch.Interface, error) {
				restrictions := action.(ktesting.WatchAction).GetWatchRestrictions()
				if restrictions.ResourceVersion != version || restrictions.Fields.String() != "metadata.name=parent" {
					t.Fatalf("watch did not resume from the named list snapshot: %+v", restrictions)
				}
				if version == "42" {
					version = "43"
					return true, nil, apierrors.NewResourceExpired("snapshot expired before watch start")
				}
				stream := watch.NewRaceFreeFake()
				stream.Modify(terminal)
				return true, stream, nil
			})

			run, err := WaitNestedPipelineRun(ctx, client.TektonV1().PipelineRuns("test"), initial, "parent")
			if err != nil || run == nil {
				t.Fatalf("expected terminal run, got %v, error %v", run, err)
			}
			if condition := run.Status.GetCondition(apis.ConditionSucceeded); condition == nil || condition.Status != corev1.ConditionFalse {
				t.Fatalf("expected the failed terminal state, got %+v", condition)
			}
		})
	}
}

func TestWaitNestedPipelineRunRecoveryHonorsDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	parent := &v1.PipelineRun{ObjectMeta: metav1.ObjectMeta{Name: "parent", Namespace: "test"}}
	client := fake.NewSimpleClientset(parent)
	stream := watch.NewRaceFreeFake()
	client.PrependWatchReactor("pipelineruns", func(ktesting.Action) (bool, watch.Interface, error) {
		return true, stream, nil
	})
	initial := watch.NewRaceFreeFake()
	initial.Stop()

	if run, err := WaitNestedPipelineRun(ctx, client.TektonV1().PipelineRuns("test"), initial, "parent"); run != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected original deadline error, got run %v, error %v", run, err)
	}
}
