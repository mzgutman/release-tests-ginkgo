package pipelines_test

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/openshift-pipelines/release-tests-ginkgo/pkg/config"

	. "github.com/onsi/ginkgo/v2" //nolint:revive,staticcheck // Ginkgo convention
	. "github.com/onsi/gomega"    //nolint:revive,staticcheck // Gomega convention
	v1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"knative.dev/pkg/apis"

	"k8s.io/apimachinery/pkg/types"

	"github.com/openshift-pipelines/release-tests-ginkgo/pkg/pipelines"
)

func runNestedPipeline(ctx context.Context, fixture string) *v1.PipelineRun {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	options := metav1.ListOptions{FieldSelector: "metadata.name=pip-parent"}
	list, err := sharedClients.PipelineRunClient.List(ctx, options)
	Expect(err).NotTo(HaveOccurred())
	Expect(list.Items).To(BeEmpty(), "each scenario requires its own namespace")
	options.ResourceVersion = list.ResourceVersion
	stream, err := sharedClients.PipelineRunClient.Watch(ctx, options)
	Expect(err).NotTo(HaveOccurred())
	defer stream.Stop()
	By(fmt.Sprintf("Create %s in namespace %s and wait for pip-parent", fixture, lastNamespace))
	oc.Create(fixture, lastNamespace)
	run, err := pipelines.WaitNestedPipelineRun(ctx, sharedClients.PipelineRunClient, stream, "pip-parent")
	Expect(err).NotTo(HaveOccurred())
	By(fmt.Sprintf("PipelineRun %s completed: %+v", run.Name, run.Status.Conditions))
	return run
}

func nestedChild(ctx context.Context, parent *v1.PipelineRun, task string) *v1.PipelineRun {
	child, err := pipelines.NestedChild(ctx, sharedClients.PipelineRunClient, parent, task)
	Expect(err).NotTo(HaveOccurred())
	return child
}

func expectNestedState(run *v1.PipelineRun, status corev1.ConditionStatus) {
	Expect(run).NotTo(BeNil())
	By(fmt.Sprintf("Check PipelineRun %s state=%s owner=%v children=%v", run.Name, status, metav1.GetControllerOf(run), run.Status.ChildReferences))
	Expect(run.Status.GetCondition(apis.ConditionSucceeded)).NotTo(BeNil())
	Expect(run.Status.GetCondition(apis.ConditionSucceeded).Status).To(Equal(status), "PipelineRun %s: %+v", run.Name, run.Status.Conditions)
	if status == corev1.ConditionTrue {
		Expect(run.Status.StartTime).NotTo(BeNil())
		Expect(run.Status.CompletionTime).NotTo(BeNil())
	}
}

func nestedTask(ctx context.Context, parent *v1.PipelineRun, task string) *v1.TaskRun {
	run, err := pipelines.NestedTask(ctx, sharedClients.TaskRunClient, parent, task)
	Expect(err).NotTo(HaveOccurred())
	return run
}

func expectNestedRuns(ctx context.Context, expected ...*v1.PipelineRun) {
	runs, err := sharedClients.PipelineRunClient.List(ctx, metav1.ListOptions{})
	Expect(err).NotTo(HaveOccurred())
	uids := make([]types.UID, len(expected))
	for i, run := range expected {
		uids[i] = run.UID
	}
	actual := make([]types.UID, len(runs.Items))
	for i, run := range runs.Items {
		actual[i] = run.UID
	}
	Expect(actual).To(ConsistOf(uids), "unexpected descendant PipelineRuns")
}

var _ = Describe("Pipelines-in-Pipelines execution and parent-child behavior: PIPELINES-46", Ordered, Serial, Label("e2e", "pipelines", "pipelines-in-pipelines", "admin"), func() {
	BeforeAll(func(ctx SpecContext) { requireNestedPipelineFeature(ctx) })
	for _, tc := range []struct {
		id, fixture, description string
		check                    func(context.Context, *v1.PipelineRun)
	}{
		{"PIPELINES-46-TC01", "inline", "runs one inline child with the submitted spec, parameters, and metadata", func(ctx context.Context, parent *v1.PipelineRun) {
			fixture, err := os.ReadFile(config.Path("testdata/pipelines-in-pipelines/positive/inline.yaml"))
			Expect(err).NotTo(HaveOccurred())
			var submitted v1.PipelineRun
			Expect(yaml.Unmarshal(fixture, &submitted)).To(Succeed())
			child := nestedChild(ctx, parent, "child")
			expectNestedState(child, corev1.ConditionTrue)
			Expect(child.Spec.PipelineSpec).To(Equal(submitted.Spec.PipelineSpec.Tasks[0].PipelineSpec))
			Expect(child.Spec.Params).To(Equal(submitted.Spec.PipelineSpec.Tasks[0].Params))
			Expect(child.Labels).To(HaveKeyWithValue("pip.example.test/scenario", "inline"))
			Expect(child.Annotations).To(HaveKeyWithValue("pip.example.test/metadata", "propagated"))
			nestedTask(ctx, child, "leaf")
			expectNestedRuns(ctx, parent, child)
		}},
		{"PIPELINES-46-TC02", "named", "runs a named child with the configured service account on its leaf Pod", func(ctx context.Context, parent *v1.PipelineRun) {
			child := nestedChild(ctx, parent, "child")
			expectNestedState(child, corev1.ConditionTrue)
			Expect(child.Spec.PipelineRef).NotTo(BeNil())
			Expect(child.Spec.PipelineRef.Name).To(Equal("pip-child"))
			Expect(child.Spec.TaskRunTemplate.ServiceAccountName).To(Equal("pip-runner"))
			leaf := nestedTask(ctx, child, "leaf")
			Expect(leaf.Spec.ServiceAccountName).To(Equal("pip-runner"))
			pod, err := sharedClients.KubeClient.Kube.CoreV1().Pods(parent.Namespace).Get(ctx, leaf.Status.PodName, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(pod.Spec.ServiceAccountName).To(Equal("pip-runner"))
			Expect(metav1.GetControllerOf(pod)).NotTo(BeNil())
			Expect(metav1.GetControllerOf(pod).UID).To(Equal(leaf.UID))
			expectNestedRuns(ctx, parent, child)
		}},
		{"PIPELINES-46-TC03", "mixed", "passes distinct inputs to sibling children and waits for both before the join", func(ctx context.Context, parent *v1.PipelineRun) {
			referenced, inline := nestedChild(ctx, parent, "referenced"), nestedChild(ctx, parent, "inline")
			expectNestedState(referenced, corev1.ConditionTrue)
			expectNestedState(inline, corev1.ConditionTrue)
			grandchild := nestedChild(ctx, inline, "grandchild")
			expectNestedState(grandchild, corev1.ConditionTrue)
			for _, tc := range []struct {
				run     *v1.PipelineRun
				message string
			}{
				{referenced, "referenced-value"},
				{inline, "inline-value"},
				{grandchild, "inline-value"},
			} {
				Expect(tc.run.Spec.Params).To(Equal(v1.Params{{Name: "message", Value: *v1.NewStructuredValues(tc.message)}}))
			}
			for _, tc := range []struct {
				run     *v1.PipelineRun
				task    string
				message string
			}{
				{parent, "regular", "regular-value"},
				{referenced, "leaf", "referenced-value"},
				{grandchild, "leaf", "inline-value"},
				{parent, "join", "joined-value"},
			} {
				task := nestedTask(ctx, tc.run, tc.task)
				Expect(task.Status.Results).To(ContainElement(v1.TaskRunResult{Name: "observed", Type: v1.ResultsTypeString, Value: *v1.NewStructuredValues(tc.message)}))
			}
			regular := nestedTask(ctx, parent, "regular")
			join := nestedTask(ctx, parent, "join")
			Expect(join.Status.StartTime).NotTo(BeNil())
			for _, sibling := range []*v1.PipelineRun{referenced, inline} {
				Expect(sibling.Status.StartTime.Time.Before(regular.Status.CompletionTime.Time)).To(BeFalse(),
					"sibling %s must start after regular completes", sibling.Name)
				Expect(join.Status.StartTime.Time.Before(sibling.Status.CompletionTime.Time)).To(BeFalse(),
					"join must start after sibling %s completes", sibling.Name)
			}
			expectNestedRuns(ctx, parent, referenced, inline, grandchild)
		}},
		{"PIPELINES-46-TC04", "workspace", "passes data from parent to child and back through the same PVC", func(ctx context.Context, parent *v1.PipelineRun) {
			child := nestedChild(ctx, parent, "child")
			expectNestedState(child, corev1.ConditionTrue)
			for _, run := range []*v1.PipelineRun{parent, child} {
				Expect(run.Spec.Workspaces).To(ConsistOf(HaveField("PersistentVolumeClaim.ClaimName", "pip-data")))
			}
			writer := nestedTask(ctx, parent, "writer")
			childReader := nestedTask(ctx, child, "reader")
			reader := nestedTask(ctx, parent, "reader")
			for _, run := range []*v1.TaskRun{writer, childReader, reader} {
				Expect(run.Spec.Workspaces).To(ConsistOf(HaveField("PersistentVolumeClaim.ClaimName", "pip-data")))
			}
			Expect(reader.Status.Results).To(ContainElement(v1.TaskRunResult{
				Name: "bytes", Type: v1.ResultsTypeString,
				Value: *v1.NewStructuredValues("6e657374656420706970656c696e650a7365636f6e64206c696e650a6368696c642077726974652d6261636b0a"),
			}))
			expectNestedRuns(ctx, parent, child)
		}},
		{"PIPELINES-46-TC05", "when", "skips the false child, runs the true child, and executes the parent continuation", func(ctx context.Context, parent *v1.PipelineRun) {
			Expect(parent.Status.SkippedTasks).To(ConsistOf(HaveField("Name", "child")))
			Expect(nestedChild(ctx, parent, "child")).To(BeNil())
			child := nestedChild(ctx, parent, "true-child")
			expectNestedState(child, corev1.ConditionTrue)
			nestedTask(ctx, child, "leaf")
			continuation := nestedTask(ctx, parent, "continuation")
			Expect(continuation.Status.Results).To(ContainElement(v1.TaskRunResult{
				Name: "continued", Type: v1.ResultsTypeString, Value: *v1.NewStructuredValues("continued"),
			}))
			expectNestedRuns(ctx, parent, child)
		}},
		{"PIPELINES-46-TC06", "finally", "runs a nested finally task after the parent main task completes", func(ctx context.Context, parent *v1.PipelineRun) {
			child := nestedChild(ctx, parent, "child")
			expectNestedState(child, corev1.ConditionTrue)
			nestedTask(ctx, child, "leaf")
			main := nestedTask(ctx, parent, "main")
			Expect(child.Status.StartTime.Time.Before(main.Status.CompletionTime.Time)).To(BeFalse())
		}},
	} {
		Describe("Scenario: "+tc.fixture, func() {
			It(tc.description+": "+tc.id, SpecTimeout(12*time.Minute), func(ctx SpecContext) {
				bounded, cancel := context.WithTimeout(ctx, 10*time.Minute)
				defer cancel()
				parent := runNestedPipeline(bounded, "testdata/pipelines-in-pipelines/positive/"+tc.fixture+".yaml")
				expectNestedState(parent, corev1.ConditionTrue)
				tc.check(bounded, parent)
			})
		})
	}
})

var _ = Describe("Pipelines-in-Pipelines failure handling and cleanup: PIPELINES-46", Ordered, Serial, Label("e2e", "pipelines", "pipelines-in-pipelines", "admin", "negative"), func() {
	BeforeAll(func(ctx SpecContext) { requireNestedPipelineFeature(ctx) })

	for _, tc := range []struct {
		id, fixture, description string
		check                    func(context.Context, *v1.PipelineRun)
	}{
		{"PIPELINES-46-TC07", "failed-child", "fails the parent and skips the dependent task when the child fails", func(ctx context.Context, parent *v1.PipelineRun) {
			child := nestedChild(ctx, parent, "child")
			expectNestedState(child, corev1.ConditionFalse)
			tasks, err := sharedClients.TaskRunClient.List(ctx, metav1.ListOptions{LabelSelector: "tekton.dev/pipelineRun=" + child.Name})
			Expect(err).NotTo(HaveOccurred())
			Expect(tasks.Items).To(HaveLen(1))
			Expect(tasks.Items[0].Status.Steps).To(HaveLen(1))
			Expect(tasks.Items[0].Status.Steps[0].Terminated).NotTo(BeNil())
			Expect(tasks.Items[0].Status.Steps[0].Terminated.ExitCode).To(Equal(int32(7)))
			Expect(parent.Status.SkippedTasks).To(ContainElement(HaveField("Name", "after-child")))
			dependents, err := sharedClients.TaskRunClient.List(ctx, metav1.ListOptions{LabelSelector: "tekton.dev/pipelineTask=after-child"})
			Expect(err).NotTo(HaveOccurred())
			Expect(dependents.Items).To(BeEmpty())
			expectNestedRuns(ctx, parent, child)
		}},
		{"PIPELINES-46-TC08", "missing-child", "fails without running tasks when the referenced child Pipeline is missing", func(ctx context.Context, parent *v1.PipelineRun) {
			condition := parent.Status.GetCondition(apis.ConditionSucceeded)
			Expect(condition.Reason).To(Equal(v1.PipelineRunReasonCouldntGetPipeline.String()))
			Expect(condition.Message).To(ContainSubstring("pip-missing"))
			Expect(nestedChild(ctx, parent, "child")).To(BeNil())
			expectNestedRuns(ctx, parent)
			tasks, err := sharedClients.TaskRunClient.List(ctx, metav1.ListOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(tasks.Items).To(BeEmpty(), "a missing child must not execute any TaskRuns")
		}},
		{"PIPELINES-46-TC09", "self-cycle", "rejects a self-reference before creating a child PipelineRun", func(ctx context.Context, parent *v1.PipelineRun) {
			Expect(parent.Status.GetCondition(apis.ConditionSucceeded).Message).To(ContainSubstring("detected cycle in pipeline-in-pipeline"))
			runs, err := sharedClients.PipelineRunClient.List(ctx, metav1.ListOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(runs.Items).To(HaveLen(1), "a self-reference must fail before creating a child chain")
			Expect(runs.Items[0].UID).To(Equal(parent.UID))
		}},
		{"PIPELINES-46-TC10", "missing-workspace", "fails the child and parent when a required child workspace is not bound", func(ctx context.Context, parent *v1.PipelineRun) {
			child := nestedChild(ctx, parent, "child")
			expectNestedState(child, corev1.ConditionFalse)
			Expect(child.Status.GetCondition(apis.ConditionSucceeded).Message).To(ContainSubstring(`workspace with name "required-data"`))
		}},
	} {
		Describe("Scenario: "+tc.fixture, func() {
			It(tc.description+": "+tc.id, SpecTimeout(12*time.Minute), func(ctx SpecContext) {
				bounded, cancel := context.WithTimeout(ctx, 10*time.Minute)
				defer cancel()
				parent := runNestedPipeline(bounded, "testdata/pipelines-in-pipelines/negative/"+tc.fixture+".yaml")
				expectNestedState(parent, corev1.ConditionFalse)
				tc.check(bounded, parent)
			})
		})
	}
	for _, tc := range []struct {
		id, fixture, description string
		childStatus              corev1.ConditionStatus
		mainStatus               string
		exitCode                 int32
	}{
		{"PIPELINES-46-TC11", "parent-main-finally", "runs child-local cleanup without masking the parent main task failure", corev1.ConditionTrue, "Succeeded", 11},
		{"PIPELINES-46-TC12", "child-main-finally", "runs child-local cleanup without masking the child main task failure", corev1.ConditionFalse, "Failed", 7},
	} {
		Describe("Scenario: "+tc.fixture, func() {
			It(tc.description+": "+tc.id, SpecTimeout(12*time.Minute), func(ctx SpecContext) {
				parent := runNestedPipeline(ctx, "testdata/pipelines-in-pipelines/negative/"+tc.fixture+".yaml")
				expectNestedState(parent, corev1.ConditionFalse)
				Expect(parent.Status.GetCondition(apis.ConditionSucceeded).Reason).To(Equal(v1.PipelineRunReasonFailed.String()))
				child := nestedChild(ctx, parent, "child")
				expectNestedState(child, tc.childStatus)
				cleanup := nestedTask(ctx, child, "cleanup")
				Expect(cleanup.Status.Results).To(ContainElement(v1.TaskRunResult{
					Name: "cleaned", Type: v1.ResultsTypeString, Value: *v1.NewStructuredValues(tc.mainStatus),
				}))
				failedRun := parent
				if tc.childStatus == corev1.ConditionFalse {
					failedRun = child
					Expect(parent.Status.SkippedTasks).To(ContainElement(HaveField("Name", "after-child")))
					dependents, err := sharedClients.TaskRunClient.List(ctx, metav1.ListOptions{LabelSelector: "tekton.dev/pipelineTask=after-child"})
					Expect(err).NotTo(HaveOccurred())
					Expect(dependents.Items).To(BeEmpty())
				} else {
					nestedTask(ctx, child, "main")
				}
				Expect(failedRun.Status.GetCondition(apis.ConditionSucceeded).Reason).To(Equal(v1.PipelineRunReasonFailed.String()))
				tasks, err := sharedClients.TaskRunClient.List(ctx, metav1.ListOptions{LabelSelector: "tekton.dev/pipelineTask=main"})
				Expect(err).NotTo(HaveOccurred())
				var failures []v1.TaskRun
				for _, task := range tasks.Items {
					if owner := metav1.GetControllerOf(&task); owner != nil && owner.UID == failedRun.UID {
						failures = append(failures, task)
					}
				}
				Expect(failures).To(HaveLen(1))
				Expect(failures[0].Status.GetCondition(apis.ConditionSucceeded)).NotTo(BeNil())
				Expect(failures[0].Status.GetCondition(apis.ConditionSucceeded).Status).To(Equal(corev1.ConditionFalse))
				Expect(failures[0].Status.Steps).To(HaveLen(1))
				Expect(failures[0].Status.Steps[0].Terminated).NotTo(BeNil())
				Expect(failures[0].Status.Steps[0].Terminated.ExitCode).To(Equal(tc.exitCode))
				expectNestedRuns(ctx, parent, child)
			})
		})
	}
})

var _ = Describe("Pipelines-in-Pipelines cluster resolution: PIPELINES-46", Ordered, Serial,
	Label("e2e", "pipelines", "pipelines-in-pipelines", "admin", "no-auto-namespace"), func() {
		var env nestedResolverEnvironment
		BeforeAll(func(ctx SpecContext) {
			env = setupNestedResolver(ctx)
		}, NodeTimeout(10*time.Minute))

		for _, tc := range []struct {
			id, source, denied string
		}{
			{"PIPELINES-46-TC13", "same", ""},
			{"PIPELINES-46-TC14", "allowed", ""},
			{"PIPELINES-46-TC15", "blocked", "is blocked"},
			{"PIPELINES-46-TC16", "unlisted", "is not allowed"},
		} {
			It(tc.id+" resolves a "+tc.source+" namespace under an explicit policy", func(ctx SpecContext) {
				source := env.sources[tc.source]
				target := types.NamespacedName{Namespace: source.Namespace, Name: source.Name}
				By(fmt.Sprintf("Check resolver GET access and leaf denial for Pipeline %s/%s (UID %s, resourceVersion %s)",
					source.Namespace, source.Name, source.UID, source.ResourceVersion))
				allowed, err := pipelines.NestedPipelineReadAllowed(ctx, sharedClients.KubeClient.Kube, env.identity, target)
				Expect(err).NotTo(HaveOccurred())
				Expect(allowed).To(BeTrue(), "resolver RBAC must allow GET even when namespace policy denies resolution")
				allowed, err = pipelines.NestedPipelineReadAllowed(ctx, sharedClients.KubeClient.Kube,
					types.NamespacedName{Namespace: env.namespace, Name: "pip-leaf"}, target)
				Expect(err).NotTo(HaveOccurred())
				Expect(allowed).To(BeFalse(), "leaf service account must not have permission to fetch the source Pipeline")

				parent := submitNestedResolverRun(ctx, env.namespace, "pip-resolver-"+tc.source, target)
				condition := parent.Status.GetCondition(apis.ConditionSucceeded)
				Expect(condition).NotTo(BeNil())
				children := sharedClients.Tekton.TektonV1().PipelineRuns(env.namespace)
				child, err := pipelines.NestedChild(ctx, children, parent, "child")
				Expect(err).NotTo(HaveOccurred())
				if tc.denied != "" {
					expectNestedState(parent, corev1.ConditionFalse)
					Expect(condition.Reason).To(Equal(v1.PipelineRunReasonCouldntGetPipeline.String()))
					Expect(condition.Message).To(ContainSubstring("access to specified namespace " + source.Namespace + " " + tc.denied))
					Expect(child).To(BeNil(), "policy denial must happen before child execution")
					Expect(parent.Status.ChildReferences).To(BeEmpty())
				} else {
					expectNestedState(parent, corev1.ConditionTrue)
					expectNestedState(child, corev1.ConditionTrue)
					Expect(child.Status.PipelineSpec).To(Equal(&source.Spec), "execute the test-owned source, not a different Pipeline")
					leaf, err := pipelines.NestedTask(ctx, sharedClients.Tekton.TektonV1().TaskRuns(env.namespace), child, "leaf")
					Expect(err).NotTo(HaveOccurred())
					Expect(leaf.Spec.ServiceAccountName).To(Equal("pip-leaf"))
					Expect(leaf.Status.Results).To(ContainElement(v1.TaskRunResult{
						Name: "source", Type: v1.ResultsTypeString, Value: *v1.NewStructuredValues("pinned-cluster-pipeline-" + tc.source),
					}))
					pod, err := sharedClients.KubeClient.Kube.CoreV1().Pods(env.namespace).Get(ctx, leaf.Status.PodName, metav1.GetOptions{})
					Expect(err).NotTo(HaveOccurred())
					Expect(pod.Spec.ServiceAccountName).To(Equal("pip-leaf"), "verify the actual execution identity")
					Expect(metav1.GetControllerOf(pod)).NotTo(BeNil())
					Expect(metav1.GetControllerOf(pod).UID).To(Equal(leaf.UID))
				}
				runs, err := children.List(ctx, metav1.ListOptions{LabelSelector: "tekton.dev/pipelineRun=" + parent.Name})
				Expect(err).NotTo(HaveOccurred())
				tasks, err := sharedClients.Tekton.TektonV1().TaskRuns(env.namespace).List(ctx,
					metav1.ListOptions{LabelSelector: "tekton.dev/pipelineRun=" + parent.Name})
				Expect(err).NotTo(HaveOccurred())
				Expect(tasks.Items).To(BeEmpty(), "the parent must not execute a leaf TaskRun itself")
				if tc.denied != "" {
					Expect(runs.Items).To(BeEmpty())
				} else {
					Expect(runs.Items).To(HaveLen(1))
					Expect(runs.Items[0].UID).To(Equal(child.UID))
				}
				current, err := sharedClients.Tekton.TektonV1().Pipelines(source.Namespace).Get(ctx, source.Name, metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
				Expect(current.UID).To(Equal(source.UID))
				Expect(current.ResourceVersion).To(Equal(source.ResourceVersion), "cluster resolution has no immutable revision parameter")
				Expect(current.Spec).To(Equal(source.Spec))
			}, SpecTimeout(12*time.Minute))
		}
	})

func submitNestedResolverRun(ctx context.Context, namespace, name string, source types.NamespacedName) *v1.PipelineRun {
	bounded, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	client := sharedClients.Tekton.TektonV1().PipelineRuns(namespace)
	options := metav1.ListOptions{FieldSelector: "metadata.name=" + name}
	list, err := client.List(bounded, options)
	Expect(err).NotTo(HaveOccurred())
	Expect(list.Items).To(BeEmpty())
	options.ResourceVersion = list.ResourceVersion
	stream, err := client.Watch(bounded, options)
	Expect(err).NotTo(HaveOccurred())
	defer stream.Stop()
	By(fmt.Sprintf("Resolve Pipeline %s/%s as a child of %s/%s", source.Namespace, source.Name, namespace, name))
	_, err = client.Create(bounded, &v1.PipelineRun{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1.PipelineRunSpec{
			TaskRunTemplate: v1.PipelineTaskRunTemplate{ServiceAccountName: "pip-leaf"},
			PipelineSpec: &v1.PipelineSpec{Tasks: []v1.PipelineTask{{
				Name: "child",
				PipelineRef: &v1.PipelineRef{ResolverRef: v1.ResolverRef{
					Resolver: "cluster",
					Params: v1.Params{
						{Name: "kind", Value: *v1.NewStructuredValues("pipeline")},
						{Name: "name", Value: *v1.NewStructuredValues(source.Name)},
						{Name: "namespace", Value: *v1.NewStructuredValues(source.Namespace)},
					},
				}},
			}}},
		},
	}, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())
	run, err := pipelines.WaitNestedPipelineRun(bounded, client, stream, name)
	Expect(err).NotTo(HaveOccurred())
	return run
}

type nestedResolverEnvironment struct {
	namespace string
	identity  types.NamespacedName
	sources   map[string]*v1.Pipeline
}

func setupNestedResolver(ctx SpecContext) nestedResolverEnvironment {
	requireNestedPipelineFeature(ctx)
	env := nestedResolverEnvironment{
		identity: types.NamespacedName{Namespace: cmp.Or(os.Getenv("TEKTON_PIPELINES_NAMESPACE"), config.TargetNamespace)},
		sources:  make(map[string]*v1.Pipeline),
	}
	data, err := os.ReadFile(config.Path("testdata/pipelines-in-pipelines/resolver/child.yaml"))
	Expect(err).NotTo(HaveOccurred())
	var fixture v1.Pipeline
	Expect(yaml.Unmarshal(data, &fixture)).To(Succeed())
	for _, scenario := range []string{"same", "allowed", "blocked", "unlisted"} {
		ns, err := sharedClients.KubeClient.Kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "pip-resolver-" + scenario + "-"},
		}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(cleanupCtx SpecContext) {
			Expect(sharedClients.KubeClient.Kube.CoreV1().Namespaces().Delete(cleanupCtx, ns.Name,
				metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &ns.UID}})).To(Succeed())
		}, NodeTimeout(time.Minute))
		input := fixture.DeepCopy()
		input.Spec.Tasks[0].TaskSpec.Steps[0].Env[0].Value = "pinned-cluster-pipeline-" + scenario
		source, err := sharedClients.Tekton.TektonV1().Pipelines(ns.Name).Create(ctx, input, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		env.sources[scenario] = source
	}
	env.namespace = env.sources["same"].Namespace
	_, err = sharedClients.KubeClient.Kube.CoreV1().ServiceAccounts(env.namespace).Create(ctx, &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: "pip-leaf"},
	}, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())

	tc, err := sharedClients.TektonConfig().Get(ctx, "config", metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	cms := sharedClients.KubeClient.Kube.CoreV1().ConfigMaps(env.identity.Namespace)
	oldPolicy, err := cms.Get(ctx, "cluster-resolver-config", metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	oldFlags, err := cms.Get(ctx, "resolvers-feature-flags", metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	restorePolicy := map[string]interface{}{"allowed-namespaces": nil, "blocked-namespaces": nil}
	for key := range restorePolicy {
		if value, exists := tc.Spec.Pipeline.ClusterResolverConfig[key]; exists {
			restorePolicy[key] = value
		}
	}
	DeferCleanup(func(cleanupCtx SpecContext) {
		By("Restore the original cluster resolver policy and reload the resolver pods")
		applyNestedResolverPolicy(cleanupCtx, env.identity.Namespace, map[string]interface{}{
			"enable-cluster-resolver": tc.Spec.Pipeline.EnableClusterResolver,
			"cluster-resolver-config": restorePolicy,
		}, map[string]string{
			"allowed-namespaces": oldPolicy.Data["allowed-namespaces"],
			"blocked-namespaces": oldPolicy.Data["blocked-namespaces"],
		}, oldFlags.Data["enable-cluster-resolver"])
	}, NodeTimeout(6*time.Minute))
	policy := map[string]string{
		"allowed-namespaces": strings.Join([]string{env.namespace, env.sources["allowed"].Namespace, env.sources["blocked"].Namespace}, ","),
		"blocked-namespaces": env.sources["blocked"].Namespace,
	}
	By("Allow only test-owned source namespaces and explicitly block one allowed namespace")
	env.identity.Name = applyNestedResolverPolicy(ctx, env.identity.Namespace, map[string]interface{}{
		"enable-cluster-resolver": true,
		"cluster-resolver-config": policy,
	}, policy, "true")
	By(fmt.Sprintf("Resolver identity is system:serviceaccount:%s:%s; leaf identity is system:serviceaccount:%s:pip-leaf",
		env.identity.Namespace, env.identity.Name, env.namespace))
	Expect(env.identity).NotTo(Equal(types.NamespacedName{Namespace: env.namespace, Name: "pip-leaf"}))
	return env
}

func applyNestedResolverPolicy(ctx context.Context, namespace string, fields map[string]interface{}, policy map[string]string, enabled string) string {
	bounded, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	patch, err := json.Marshal(map[string]interface{}{"spec": map[string]interface{}{"pipeline": fields}})
	Expect(err).NotTo(HaveOccurred())
	_, err = sharedClients.TektonConfig().Patch(bounded, "config", types.MergePatchType, patch, metav1.PatchOptions{})
	Expect(err).NotTo(HaveOccurred())
	cms := sharedClients.KubeClient.Kube.CoreV1().ConfigMaps(namespace)
	Expect(pipelines.WaitNestedResolverConfig(bounded, cms, "cluster-resolver-config", policy)).To(Succeed())
	Expect(pipelines.WaitNestedResolverConfig(bounded, cms, "resolvers-feature-flags",
		map[string]string{"enable-cluster-resolver": enabled})).To(Succeed())
	identity, err := pipelines.RestartNestedResolvers(bounded, sharedClients.KubeClient.Kube, namespace)
	Expect(err).NotTo(HaveOccurred())
	return identity
}
