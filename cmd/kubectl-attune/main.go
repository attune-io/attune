/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
	sigsyaml "sigs.k8s.io/yaml"

	attunev1alpha1 "github.com/attune-io/attune/api/v1alpha1"
	"github.com/attune-io/attune/internal/cluster"
	pkgdefaults "github.com/attune-io/attune/pkg/defaults"
)

var version = "dev"

const (
	structuredOutputUsage = "Output format: json|yaml (status), yaml (diff), csv (savings and recommendations)"
	sourcePolicy          = "policy"
	sourceNamespace       = "namespace default"
	sourceCluster         = "cluster default"
	// sourceMergedDefaults is used when both cluster and namespace defaults CRs
	// exist and were combined (3-tier merge); individual fields may come from either layer.
	sourceMergedDefaults = "merged defaults (namespace+cluster)"
	sourceBuiltIn        = "built-in default"
	sourceRuntimeProfile = "runtime profile"
	// Container rows use the shorter built-in word. Other explain lines
	// keep sourceBuiltIn.
	sourceBuiltInContainer  = "built-in"
	sourceDefaults          = "defaults"
	sourceNamespaceDefaults = "namespace defaults"
	sourceClusterDefaults   = "cluster defaults"
	unsetValue              = "<unset>"
)

var gvr = schema.GroupVersionResource{
	Group:    "attune.io",
	Version:  "v1alpha1",
	Resource: "attunepolicies",
}

var cmGVR = schema.GroupVersionResource{
	Group:    "",
	Version:  "v1",
	Resource: "configmaps",
}

var defaultsGVR = schema.GroupVersionResource{
	Group:    "attune.io",
	Version:  "v1alpha1",
	Resource: "attunedefaults",
}

var namespaceDefaultsGVR = schema.GroupVersionResource{
	Group:    "attune.io",
	Version:  "v1alpha1",
	Resource: "attunenamespacedefaults",
}

type selectedDefaults struct {
	defaults *attunev1alpha1.AttuneDefaults
	source   string
	// namespace and cluster are the objects before CombineDefaultsLayers.
	// Nil when that layer is absent. Container rows use them to name the layer.
	namespace *attunev1alpha1.AttuneDefaults
	cluster   *attunev1alpha1.AttuneDefaults
}

type dynamicClientFactory func(kubeconfigPath, context string) (dynamic.Interface, string, error)

func main() {
	os.Exit(run(os.Args[1:], buildDynamicClient))
}

func run(args []string, buildClient dynamicClientFactory) int {
	fs := flag.NewFlagSet("kubectl-attune", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	namespace := fs.String("n", "", "Namespace (defaults to current context namespace)")
	fs.StringVar(namespace, "namespace", "", "Namespace (defaults to current context namespace)")
	allNamespaces := fs.Bool("A", false, "List across all namespaces")
	fs.BoolVar(allNamespaces, "all-namespaces", false, "List across all namespaces")
	kubeconfig := fs.String("kubeconfig", "", "Path to kubeconfig file")
	output := fs.String("o", "", structuredOutputUsage)
	fs.StringVar(output, "output", "", structuredOutputUsage)
	watch := fs.Bool("w", false, "Watch mode: refresh status every 10 seconds (status command only)")
	fs.BoolVar(watch, "watch", false, "Watch mode: refresh status every 10 seconds (status command only)")
	sortBy := fs.String("sort-by", "", "Sort output: name, namespace, savings, age (status/savings commands)")
	filter := fs.String("filter", "", "Filter policies by Ready condition reason or message: degraded, pending, collecting, ready, noworkloads, conflictcheckfailed, invalidconfig (status command)")
	contexts := fs.String("contexts", "", "Comma-separated kubeconfig contexts to query (multi-cluster)")
	allContexts := fs.Bool("all-contexts", false, "Query all contexts in kubeconfig (multi-cluster)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: kubectl attune <command> [flags]")
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintln(os.Stderr, "Commands:")
		fmt.Fprintln(os.Stderr, "  status            Show policy status, workload counts, and conditions")
		fmt.Fprintln(os.Stderr, "  savings           Show estimated CPU/memory savings per policy (sum across live pods)")
		fmt.Fprintln(os.Stderr, "  recommendations   Show per-container sizing recommendations")
		fmt.Fprintln(os.Stderr, "  export            List exported recommendations from ConfigMaps (GitOps)")
		fmt.Fprintln(os.Stderr, "  explain           Show recommendation reasoning for one policy")
		fmt.Fprintln(os.Stderr, "  preview           Preview per-pod resource changes before promoting type")
		fmt.Fprintln(os.Stderr, "  history           Show resize history (including eviction fallbacks)")
		fmt.Fprintln(os.Stderr, "  diff              Show resource change diffs from recommendations")
		fmt.Fprintln(os.Stderr, "  wizard            Interactive policy creation and type promotion")
		fmt.Fprintln(os.Stderr, "  doctor            Check cluster version, pods/resize, cgroup v2, and Prometheus")
		fmt.Fprintln(os.Stderr, "  version           Print plugin version")
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintln(os.Stderr, "Flags:")
		fs.PrintDefaults()
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintln(os.Stderr, "Structured output note:")
		fmt.Fprintln(os.Stderr, "  -o json|yaml is supported with status. -o yaml is supported with diff.")
		fmt.Fprintln(os.Stderr, "  -o csv is supported with savings and recommendations.")
		fmt.Fprintln(os.Stderr, "  For raw AttunePolicy objects with other commands, use kubectl get attunepolicy -o json|yaml.")
	}

	if len(args) == 0 {
		fs.Usage()
		return 1
	}

	remainingArgs := args[1:]
	cmd := args[0]
	if cmd == "--help" || cmd == "-h" || cmd == "help" {
		fs.Usage()
		return 0
	}
	if cmd == "version" {
		fmt.Printf("kubectl-attune %s\n", version)
		return 0
	}
	if !isKnownCommand(cmd) {
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n", cmd)
		if suggestion := suggestCommand(cmd); suggestion != "" {
			fmt.Fprintf(os.Stderr, "Did you mean %q?\n", suggestion)
		}
		fs.Usage()
		return 1
	}

	if err := fs.Parse(remainingArgs); err != nil {
		return 2
	}
	parsedArgs := fs.Args()
	if isZeroArgCommand(cmd) {
		if err := zeroArgCommandArgs(cmd, parsedArgs); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return 1
		}
	}
	if err := structuredOutputCommandError(cmd, *output); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	if *watch && cmd != "status" {
		fmt.Fprintf(os.Stderr, "Error: --watch is supported only with the status command\n")
		return 1
	}
	if *filter != "" && cmd != "status" {
		fmt.Fprintf(os.Stderr, "Error: --filter is supported only with the status command\n")
		return 1
	}
	if *sortBy != "" && !validSortBy(*sortBy) {
		fmt.Fprintf(os.Stderr, "Error: --sort-by must be one of name, namespace, savings, age\n")
		return 1
	}
	if *sortBy != "" && cmd != "status" && cmd != "savings" {
		fmt.Fprintf(os.Stderr, "Error: --sort-by is supported only with the status and savings commands\n")
		return 1
	}

	isMultiCtx := *allContexts || *contexts != ""
	if isMultiCtx {
		if cmd == "explain" || cmd == "preview" || cmd == "wizard" || cmd == "export" || cmd == "doctor" {
			fmt.Fprintf(os.Stderr, "Error: %s requires a single cluster context; remove --contexts/--all-contexts\n", cmd)
			return 1
		}
		if *output != "" {
			fmt.Fprintf(os.Stderr, "Error: -o %s is not supported with --contexts or --all-contexts\n", *output)
			return 1
		}
		if *watch {
			fmt.Fprintf(os.Stderr, "Error: --watch is not supported with --contexts or --all-contexts\n")
			return 1
		}
	}

	policyName := ""
	if cmd == "explain" || cmd == "preview" {
		name, err := policyNameArg(cmd, parsedArgs)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return 1
		}
		policyName = name
	}

	ctx := context.Background()

	// Multi-cluster mode: fetch from all requested contexts and render.
	if isMultiCtx {
		ctxList, err := resolveContexts(*kubeconfig, *contexts, *allContexts)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return 1
		}
		items, warnings, exportDefaults := fetchMultiCluster(ctx, *kubeconfig, ctxList, *namespace, *allNamespaces, buildClient)
		for _, w := range warnings {
			fmt.Fprintf(os.Stderr, "WARNING: %s\n", w)
		}
		switch cmd {
		case "status":
			printStatusItems(items, *sortBy, *filter, exportDefaults)
		case "savings":
			if *output == "csv" {
				printSavingsCSV(items, *sortBy)
			} else {
				printSavingsItems(items, *sortBy)
			}
		case "recommendations":
			if *output == "csv" {
				printRecommendationsCSV(items)
			} else {
				printRecommendationsItems(items, exportDefaults)
			}
		case "history":
			printHistoryItems(items)
		case "diff":
			printDiffItems(items, "")
		}
		if multiClusterFailed(len(ctxList), len(warnings), len(items)) {
			return 1
		}
		return 0
	}

	dynClient, currentNamespace, err := buildClient(*kubeconfig, "")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}

	if *namespace == "" && !*allNamespaces {
		if currentNamespace == "" {
			currentNamespace = "default"
		}
		*namespace = currentNamespace
	}
	if *allNamespaces {
		*namespace = ""
	}
	if (*output == "json" || *output == "yaml") && cmd != "diff" {
		printStructured(ctx, dynClient, *namespace, *output)
		return 0
	}

	switch cmd {
	case "status":
		if *watch {
			watchStatus(ctx, dynClient, *namespace, *sortBy, *filter)
		} else {
			printStatus(ctx, dynClient, *namespace, *sortBy, *filter)
		}
	case "savings":
		if *output == "csv" {
			printSavingsCSV(fetchPolicies(ctx, dynClient, *namespace).Items, *sortBy)
		} else {
			printSavings(ctx, dynClient, *namespace, *sortBy)
		}
	case "recommendations":
		if *output == "csv" {
			printRecommendationsCSV(fetchPolicies(ctx, dynClient, *namespace).Items)
		} else {
			printRecommendations(ctx, dynClient, *namespace)
		}
	case "export":
		return runExportList(ctx, dynClient, *namespace, *allNamespaces, parsedArgs)
	case "explain":
		var caps *cluster.Capabilities
		if disc, nodes, err := buildDoctorDiscovery(*kubeconfig, ""); err == nil {
			discovered, discErr := cluster.Discover(ctx, disc, nodes)
			if discErr == nil {
				caps = discovered
			}
		}
		printExplainCaps(ctx, dynClient, *namespace, policyName, caps)
	case "history":
		printHistory(ctx, dynClient, *namespace)
	case "preview":
		printPreview(ctx, dynClient, *namespace, policyName)
	case "diff":
		printDiff(ctx, dynClient, *namespace, *output)
	case "wizard":
		return runWizard(ctx, dynClient, *namespace, parsedArgs, newInteractivePrompter())
	case "doctor":
		disc, nodes, err := buildDoctorDiscovery(*kubeconfig, "")
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return 1
		}
		opAuth := detectManagerPrometheusOperatorAuth(ctx, *kubeconfig)
		return runDoctor(ctx, os.Stdout, os.Stderr, disc, nodes, dynClient, *namespace, pingPrometheusHealthy, opAuth)
	}
	return 0
}

func buildDynamicClient(kubeconfigPath, contextOverride string) (dynamic.Interface, string, error) {
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfigPath != "" {
		loadingRules.ExplicitPath = kubeconfigPath
	}
	overrides := &clientcmd.ConfigOverrides{}
	if contextOverride != "" {
		overrides.CurrentContext = contextOverride
	}
	kubeConfig := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, overrides)
	currentNamespace, _, err := kubeConfig.Namespace()
	if err != nil || currentNamespace == "" {
		currentNamespace = "default"
	}
	config, err := kubeConfig.ClientConfig()
	if err != nil {
		return nil, "", err
	}
	dynClient, err := dynamic.NewForConfig(config)
	if err != nil {
		return nil, "", err
	}
	return dynClient, currentNamespace, nil
}

var pluginCommands = []string{
	"status", "savings", "recommendations", "explain", "history",
	"preview", "version", "wizard", "diff", "export", "doctor",
}

func isKnownCommand(cmd string) bool {
	for _, c := range pluginCommands {
		if cmd == c {
			return true
		}
	}
	return false
}

func validSortBy(v string) bool {
	switch strings.ToLower(v) {
	case "name", "namespace", "savings", "age":
		return true
	default:
		return false
	}
}

func suggestCommand(unknown string) string {
	lower := strings.ToLower(unknown)
	var prefixHits []string
	best := ""
	bestDist := len(lower) + 8
	for _, k := range pluginCommands {
		kl := strings.ToLower(k)
		if strings.HasPrefix(kl, lower) && lower != kl {
			prefixHits = append(prefixHits, k)
		}
		d := levenshtein(lower, kl)
		if d < bestDist {
			bestDist = d
			best = k
		}
	}
	if len(prefixHits) == 1 {
		return prefixHits[0]
	}
	maxDist := 2
	if len(lower) <= 4 {
		maxDist = 1
	}
	if best != "" && bestDist <= maxDist {
		return best
	}
	return ""
}

func levenshtein(a, b string) int {
	if a == b {
		return 0
	}
	if a == "" {
		return len(b)
	}
	if b == "" {
		return len(a)
	}
	prev := make([]int, len(b)+1)
	curr := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		curr[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			best := del
			if ins < best {
				best = ins
			}
			if sub < best {
				best = sub
			}
			curr[j] = best
		}
		prev, curr = curr, prev
	}
	return prev[len(b)]
}

func isZeroArgCommand(cmd string) bool {
	switch cmd {
	case "status", "savings", "recommendations", "history", "diff", "doctor":
		return true
	default:
		return false
	}
}

func zeroArgCommandArgs(cmd string, args []string) error {
	if len(args) == 0 {
		return nil
	}
	return fmt.Errorf("%s accepts no positional arguments. Remove %q", cmd, args[0])
}

func explainPolicyName(args []string) (string, error) {
	return policyNameArg("explain", args)
}

func policyNameArg(cmd string, args []string) (string, error) {
	switch len(args) {
	case 0:
		return "", fmt.Errorf("%s requires a policy name", cmd)
	case 1:
		return args[0], nil
	default:
		return "", fmt.Errorf("%s accepts exactly one policy name. Put flags before the policy name, for example: kubectl attune %s -n production %s", cmd, cmd, args[0])
	}
}

func structuredOutputCommandError(cmd, output string) error {
	if output == "" {
		return nil
	}
	if cmd == "diff" {
		if output == "yaml" {
			return nil
		}
		return fmt.Errorf("-o %s is not supported with diff; use -o yaml for patch manifests", output)
	}
	if output == "csv" {
		if cmd == "savings" || cmd == "recommendations" {
			return nil
		}
		return fmt.Errorf("-o csv is supported only with savings and recommendations")
	}
	if output != "json" && output != "yaml" {
		return fmt.Errorf("unsupported output format %q, use json or yaml", output)
	}
	if cmd == "status" {
		return nil
	}
	return fmt.Errorf("-o %s is supported only with the status command. For raw AttunePolicy objects, use kubectl get attunepolicy -o %s", output, output)
}

func fetchPolicies(ctx context.Context, dynClient dynamic.Interface, namespace string) *unstructured.UnstructuredList {
	list, err := dynClient.Resource(gvr).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) || isNoResourceMatch(err) {
			fmt.Fprintln(os.Stderr, "Error: Attune CRDs are not installed in this cluster.")
			fmt.Fprintln(os.Stderr, "Install the operator first:")
			fmt.Fprintln(os.Stderr, "  helm install attune oci://ghcr.io/attune-io/charts/attune")
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "Error listing policies: %v\n", err)
		os.Exit(1)
	}
	return list
}

// isNoResourceMatch checks if the error indicates the CRD/resource type
// does not exist on the API server (common when the operator isn't installed).
func isNoResourceMatch(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "the server could not find the requested resource") ||
		strings.Contains(msg, "no matches for kind")
}

// policyGetErrorMessage is the stderr text for explain/preview Get failures.
func policyGetErrorMessage(namespace, policyName string, err error) string {
	if isNoResourceMatch(err) {
		return "Error: Attune CRDs are not installed in this cluster.\n" +
			"Install the operator first:\n" +
			"  helm install attune oci://ghcr.io/attune-io/charts/attune"
	}
	if apierrors.IsNotFound(err) {
		return fmt.Sprintf("Error: policy %s/%s not found.\nList policies with: kubectl attune status -n %s",
			namespace, policyName, namespace)
	}
	return fmt.Sprintf("Error fetching policy %s/%s: %v", namespace, policyName, err)
}

func exitPolicyGet(namespace, policyName string, err error) {
	fmt.Fprintln(os.Stderr, policyGetErrorMessage(namespace, policyName, err))
	os.Exit(1)
}

func printStatus(ctx context.Context, dynClient dynamic.Interface, namespace, sortByFlag, filterFlag string) {
	list := fetchPolicies(ctx, dynClient, namespace)
	printStatusItems(list.Items, sortByFlag, filterFlag, defaultsForPolicies(ctx, dynClient, list.Items))
}

func printStatusItems(allItems []unstructured.Unstructured, sortByFlag, filterFlag string, defaultsByNS map[string]*attunev1alpha1.AttuneDefaults) {
	if len(allItems) == 0 {
		fmt.Println("No AttunePolicies found.")
		return
	}

	items := filterPolicies(allItems, filterFlag)
	if len(items) == 0 {
		fmt.Println("No AttunePolicies match the filter.")
		return
	}
	sortPolicies(items, sortByFlag)

	showCluster := hasClusterAnnotation(items)
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 3, ' ', 0)
	if showCluster {
		fmt.Fprintln(w, "CLUSTER\tNAMESPACE\tNAME\tTYPE\tWORKLOADS\tPENDING\tRESIZED\tREADY\tRESIZING\tDEGRADED\tSCHEDULE\tCANARY\tEXPORT\tAGE")
	} else {
		fmt.Fprintln(w, "NAMESPACE\tNAME\tTYPE\tWORKLOADS\tPENDING\tRESIZED\tREADY\tRESIZING\tDEGRADED\tSCHEDULE\tCANARY\tEXPORT\tAGE")
	}

	for _, item := range items {
		ns := item.GetNamespace()
		name := item.GetName()
		mode := getNestedString(item, "spec", "updateStrategy", "type")
		workloads := getNestedInt64(item, "status", "workloads", "discovered")
		pending := getNestedInt64(item, "status", "workloads", "pending")
		resized := getNestedInt64(item, "status", "workloads", "resized")
		ready := policyReadyReason(item)
		resizing := getConditionReason(item, "Resizing")
		if blocked := resizeBlockedCLIReason(item); blocked != "" {
			resizing = blocked
		}
		degraded := getConditionReason(item, "Degraded")
		schedule := getConditionReason(item, "ScheduleBlocked")
		canary := formatCanaryStatus(item)
		exportMode := formatExportMode(item, defaultsForItem(defaultsByNS, item))
		age := formatAge(item.GetCreationTimestamp().Time)

		if showCluster {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\t%d\t%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				itemCluster(item), ns, name, mode, workloads, pending, resized, ready, resizing, degraded, schedule, canary, exportMode, age)
		} else {
			fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%d\t%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				ns, name, mode, workloads, pending, resized, ready, resizing, degraded, schedule, canary, exportMode, age)
		}
	}

	if err := w.Flush(); err != nil {
		fmt.Fprintf(os.Stderr, "Error flushing output: %v\n", err)
	}

	// Show per-workload errors when present.
	for _, item := range allItems {
		errors, found, _ := unstructured.NestedSlice(item.Object, "status", "workloadErrors")
		if !found || len(errors) == 0 {
			continue
		}
		prefix := ""
		if showCluster {
			prefix = fmt.Sprintf("[%s] ", itemCluster(item))
		}
		fmt.Fprintf(os.Stderr, "\n%sWorkload errors for %s/%s:\n", prefix, item.GetNamespace(), item.GetName())
		for _, e := range errors {
			entry, ok := e.(map[string]interface{})
			if !ok {
				continue
			}
			wl, _ := entry["workload"].(string)
			msg, _ := entry["error"].(string)
			fmt.Fprintf(os.Stderr, "  %s: %s\n", wl, msg)
		}
	}
}

func watchStatus(ctx context.Context, dynClient dynamic.Interface, namespace, sortByFlag, filterFlag string) {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()

	for {
		// Clear screen and move cursor to top-left.
		fmt.Print("\033[2J\033[H")
		printStatus(ctx, dynClient, namespace, sortByFlag, filterFlag)
		fmt.Printf("\nLast refresh: %s  (Ctrl+C to stop)\n", time.Now().Format("15:04:05"))

		select {
		case <-ctx.Done():
			return
		case <-time.After(10 * time.Second):
		}
	}
}

func printSavings(ctx context.Context, dynClient dynamic.Interface, namespace, sortByFlag string) {
	list := fetchPolicies(ctx, dynClient, namespace)
	printSavingsItems(list.Items, sortByFlag)
}

func printSavingsItems(items []unstructured.Unstructured, sortByFlag string) {
	if len(items) == 0 {
		fmt.Println("No AttunePolicies found.")
		return
	}

	sortPolicies(items, sortByFlag)
	showCluster := hasClusterAnnotation(items)

	w := tabwriter.NewWriter(os.Stdout, 0, 4, 3, ' ', 0)
	if showCluster {
		fmt.Fprintln(w, "CLUSTER\tNAMESPACE\tNAME\tCPU SAVED\tMEMORY SAVED\t% SAVED\tEST. MONTHLY")
	} else {
		fmt.Fprintln(w, "NAMESPACE\tNAME\tCPU SAVED\tMEMORY SAVED\t% SAVED\tEST. MONTHLY")
	}

	var totalCPUMillis, totalCPUTotalMillis, totalMemBytes int64
	var totalMonthlyCents int64
	hasTotals := false
	hasMemTotals := false

	for _, item := range items {
		ns := item.GetNamespace()
		name := item.GetName()
		cpuSaved := getNestedString(item, "status", "savings", "cpuRequestReduction")
		cpuTotal := getNestedString(item, "status", "savings", "cpuRequestTotal")
		memSaved := getNestedString(item, "status", "savings", "memoryRequestReduction")
		estMonthly := getNestedString(item, "status", "savings", "estimatedMonthlySavings")

		// Accumulate totals from raw values before formatting.
		if q, err := resource.ParseQuantity(cpuSaved); err == nil {
			totalCPUMillis += q.MilliValue()
			hasTotals = true
		}
		if q, err := resource.ParseQuantity(cpuTotal); err == nil {
			totalCPUTotalMillis += q.MilliValue()
		}
		if q, err := resource.ParseQuantity(memSaved); err == nil {
			totalMemBytes += q.Value()
			hasMemTotals = true
		}
		totalMonthlyCents += parseDollarCents(estMonthly)

		if cpuSaved == "" {
			cpuSaved = "-"
		}
		memSaved = formatMemory(memSaved)
		if memSaved == "" {
			memSaved = "-"
		}
		if estMonthly == "" {
			estMonthly = "-"
		}
		pctSaved := savingsPercent(cpuSaved, cpuTotal)

		if showCluster {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				itemCluster(item), ns, name, cpuSaved, memSaved, pctSaved, estMonthly)
		} else {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
				ns, name, cpuSaved, memSaved, pctSaved, estMonthly)
		}
	}

	// Print totals when any policy has CPU savings, memory savings, or both.
	// Gating on CPU alone hid a memory-only total.
	if hasTotals || hasMemTotals {
		totalCPU := "-"
		if hasTotals {
			totalCPU = resource.NewMilliQuantity(totalCPUMillis, resource.DecimalSI).String()
		}
		totalMem := "-"
		if hasMemTotals {
			totalMem = formatMemory(fmt.Sprintf("%d", totalMemBytes))
			if totalMem == "" {
				totalMem = "-"
			}
		}
		totalPct := "-"
		if totalCPUTotalMillis > 0 {
			totalPct = fmt.Sprintf("%.0f%%", float64(totalCPUMillis)*100.0/float64(totalCPUTotalMillis))
		}
		totalMonthly := "-"
		if totalMonthlyCents > 0 {
			totalMonthly = fmt.Sprintf("$%.2f", float64(totalMonthlyCents)/100.0)
		}
		ec := ""
		if showCluster {
			ec = "\t"
		}
		fmt.Fprintln(w, ec+"\t\t\t\t\t")
		fmt.Fprintf(w, "%s\tTOTAL\t%s\t%s\t%s\t%s\n",
			ec, totalCPU, totalMem, totalPct, totalMonthly)
	}

	if err := w.Flush(); err != nil {
		fmt.Fprintf(os.Stderr, "Error flushing output: %v\n", err)
	}
}

func writeCSV(rows [][]string) {
	w := csv.NewWriter(os.Stdout)
	if err := w.WriteAll(rows); err != nil {
		fmt.Fprintf(os.Stderr, "Error writing csv: %v\n", err)
	}
}

func printSavingsCSV(items []unstructured.Unstructured, sortByFlag string) {
	sortPolicies(items, sortByFlag)
	showCluster := hasClusterAnnotation(items)
	header := []string{"namespace", "name", "cpu_saved", "memory_saved", "pct_saved", "est_monthly"}
	if showCluster {
		header = append([]string{"cluster"}, header...)
	}
	rows := make([][]string, 0, 1+len(items))
	rows = append(rows, header)
	for _, item := range items {
		cpuSaved := getNestedString(item, "status", "savings", "cpuRequestReduction")
		cpuTotal := getNestedString(item, "status", "savings", "cpuRequestTotal")
		memSaved := formatMemory(getNestedString(item, "status", "savings", "memoryRequestReduction"))
		estMonthly := getNestedString(item, "status", "savings", "estimatedMonthlySavings")
		row := []string{item.GetNamespace(), item.GetName(), cpuSaved, memSaved, savingsPercent(cpuSaved, cpuTotal), estMonthly}
		if showCluster {
			row = append([]string{itemCluster(item)}, row...)
		}
		rows = append(rows, row)
	}
	writeCSV(rows)
}

func getNestedString(obj unstructured.Unstructured, fields ...string) string {
	val, found, err := unstructured.NestedString(obj.Object, fields...)
	if err != nil || !found {
		return ""
	}
	return val
}

func configuredCanaryPercentage(item unstructured.Unstructured) string {
	pct, ok := nestedInt(item, "spec", "updateStrategy", "canary", "percentage")
	if !ok || pct == 0 {
		return ""
	}
	return strconv.FormatInt(pct, 10)
}

func getNestedInt64(obj unstructured.Unstructured, fields ...string) int64 {
	val, found, err := unstructured.NestedInt64(obj.Object, fields...)
	if err != nil || !found {
		return 0
	}
	return val
}

func getNestedBool(obj unstructured.Unstructured, fields ...string) bool {
	val, found, err := unstructured.NestedBool(obj.Object, fields...)
	if err != nil || !found {
		return false
	}
	return val
}

// getConditionReason returns "Status/Reason" for the named condition, or "-".
func getConditionReason(obj unstructured.Unstructured, conditionType string) string {
	conditions, found, err := unstructured.NestedSlice(obj.Object, "status", "conditions")
	if err != nil || !found {
		return "-"
	}

	for _, c := range conditions {
		cond, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		ct, _ := cond["type"].(string)
		if ct == conditionType {
			status, _ := cond["status"].(string)
			reason, _ := cond["reason"].(string)
			if reason != "" {
				return reason
			}
			return status
		}
	}

	return "-"
}

// resizeBlockedCLIReason is the ResizeBlocked reason shown in status/explain
// when apply is skipped for a user-visible list or freeze block.
func resizeBlockedCLIReason(item unstructured.Unstructured) string {
	blocked := getConditionReason(item, "ResizeBlocked")
	switch blocked {
	case "NamespaceFrozen", "HPAListUnavailable", "VPAListUnavailable":
		return blocked
	default:
		return ""
	}
}

func printRecommendations(ctx context.Context, dynClient dynamic.Interface, namespace string) {
	list := fetchPolicies(ctx, dynClient, namespace)
	printRecommendationsItems(list.Items, defaultsForPolicies(ctx, dynClient, list.Items))
}

func printRecommendationsItems(items []unstructured.Unstructured, defaultsByNS map[string]*attunev1alpha1.AttuneDefaults) {
	if len(items) == 0 {
		fmt.Println("No AttunePolicies found.")
		return
	}

	showCluster := hasClusterAnnotation(items)
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 3, ' ', 0)
	if showCluster {
		fmt.Fprintln(w, "CLUSTER\tNAMESPACE\tPOLICY\tWORKLOAD\tCONTAINER\tCPU REQ\tCPU REC\tMEM REQ\tMEM REC\tGRADE\tCONFIDENCE / STATUS")
	} else {
		fmt.Fprintln(w, "NAMESPACE\tPOLICY\tWORKLOAD\tCONTAINER\tCPU REQ\tCPU REC\tMEM REQ\tMEM REC\tGRADE\tCONFIDENCE / STATUS")
	}

	var collecting int
	for _, item := range items {
		ns := item.GetNamespace()
		policyName := item.GetName()
		cluster := itemCluster(item)
		recs, found, _ := unstructured.NestedSlice(item.Object, "status", "recommendations")
		if !found || len(recs) == 0 {
			// ConflictCheckFailed (and Ready=False with workloadErrors) is not
			// bootstrap collection. Last-known recs may be empty this cycle.
			if !policyShowsReadyFailure(item) {
				collecting++
			}
			if showCluster {
				fmt.Fprintf(w, "%s\t%s\t%s\t-\t-\t-\t-\t-\t-\t-\t%s\n",
					cluster, ns, policyName, policyReadyReason(item))
			} else {
				fmt.Fprintf(w, "%s\t%s\t-\t-\t-\t-\t-\t-\t-\t%s\n",
					ns, policyName, policyReadyReason(item))
			}
			continue
		}

		for _, r := range recs {
			rec, ok := r.(map[string]interface{})
			if !ok {
				continue
			}
			workload, _ := rec["workload"].(string)
			containers, _ := rec["containers"].([]interface{})

			for _, c := range containers {
				cont, ok := c.(map[string]interface{})
				if !ok {
					continue
				}
				name, _ := cont["name"].(string)
				confidence, _ := cont["confidence"].(float64)

				current, _ := cont["current"].(map[string]interface{})
				recommended, _ := cont["recommended"].(map[string]interface{})

				curCPU, _ := current["cpuRequest"].(string)
				recCPU, _ := recommended["cpuRequest"].(string)
				curMem, _ := current["memoryRequest"].(string)
				recMem, _ := recommended["memoryRequest"].(string)
				grade := recommendationGrade(rec, curCPU, recCPU, curMem, recMem)
				confOrStatus := recConfidenceOrStatus(rec, confidence)

				if showCluster {
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
						cluster, ns, policyName, workload, name, curCPU, recCPU, curMem, recMem, grade, confOrStatus)
				} else {
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
						ns, policyName, workload, name, curCPU, recCPU, curMem, recMem, grade, confOrStatus)
				}
			}
		}
	}

	if err := w.Flush(); err != nil {
		fmt.Fprintf(os.Stderr, "Error flushing output: %v\n", err)
	}
	if collecting > 0 {
		noun := "policies"
		if collecting == 1 {
			noun = "policy"
		}
		fmt.Fprintf(os.Stderr, "\n%d %s collecting data. Run 'kubectl attune status' for details.\n",
			collecting, noun)
	}
	printReadyFailureWarnings(items)

	// Export mode awareness (issues #145, #146): surface that some policies write
	// recommendations to ConfigMaps instead of (or in addition to) direct resizes.
	hasExport := false
	for _, item := range items {
		if effectiveConfigMapEnabled(item, defaultsForItem(defaultsByNS, item)) {
			hasExport = true
			break
		}
	}
	if hasExport {
		fmt.Fprintln(os.Stderr, "\nOne or more policies use export mode (ConfigMap). Recommendations are also written to <policy>-<workload>-recommendations ConfigMaps for GitOps.")
		fmt.Fprintln(os.Stderr, "Run 'kubectl attune export list' to inspect the exported values with last-updated timestamps. In Recommend+export, no direct resizes occur.")
	}
}

func printRecommendationsCSV(items []unstructured.Unstructured) {
	showCluster := hasClusterAnnotation(items)
	header := []string{"namespace", "policy", "workload", "container", "cpu_req", "cpu_rec", "mem_req", "mem_rec", "grade", "confidence_or_status"}
	if showCluster {
		header = append([]string{"cluster"}, header...)
	}
	rows := make([][]string, 0, 1+len(items))
	rows = append(rows, header)
	for _, item := range items {
		recs, found, _ := unstructured.NestedSlice(item.Object, "status", "recommendations")
		if !found || len(recs) == 0 {
			row := []string{item.GetNamespace(), item.GetName(), "", "", "", "", "", "", "-", policyReadyReason(item)}
			if showCluster {
				row = append([]string{itemCluster(item)}, row...)
			}
			rows = append(rows, row)
			continue
		}
		for _, r := range recs {
			rec, ok := r.(map[string]interface{})
			if !ok {
				continue
			}
			workload, _ := rec["workload"].(string)
			containers, _ := rec["containers"].([]interface{})
			for _, c := range containers {
				cont, ok := c.(map[string]interface{})
				if !ok {
					continue
				}
				name, _ := cont["name"].(string)
				confidence, _ := cont["confidence"].(float64)
				current, _ := cont["current"].(map[string]interface{})
				recommended, _ := cont["recommended"].(map[string]interface{})
				curCPU, _ := current["cpuRequest"].(string)
				recCPU, _ := recommended["cpuRequest"].(string)
				curMem, _ := current["memoryRequest"].(string)
				recMem, _ := recommended["memoryRequest"].(string)
				row := []string{
					item.GetNamespace(), item.GetName(), workload, name,
					curCPU, recCPU, curMem, recMem, recommendationGrade(rec, curCPU, recCPU, curMem, recMem),
					recConfidenceOrStatus(rec, confidence),
				}
				if showCluster {
					row = append([]string{itemCluster(item)}, row...)
				}
				rows = append(rows, row)
			}
		}
	}
	writeCSV(rows)
}

// runExportList handles the "export" top-level command and its subcommands (currently only "list").
func runExportList(ctx context.Context, dynClient dynamic.Interface, namespace string, allNamespaces bool, args []string) int {
	sub := "list"
	if len(args) > 0 {
		sub = args[0]
	} else {
		// Small UX hint when user types just "kubectl attune export"
		fmt.Fprintln(os.Stderr, "(defaulting to 'list')")
	}
	if sub != "list" {
		fmt.Fprintf(os.Stderr, "Error: 'export' supports only the 'list' subcommand (kubectl attune export or kubectl attune export list)\n")
		return 1
	}
	if len(args) > 1 {
		fmt.Fprintf(os.Stderr, "Error: export list takes no additional arguments (flags like -n/-A control scope)\n")
		return 1
	}
	if err := printExportList(ctx, dynClient, namespace, allNamespaces); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	return 0
}

// printExportList renders the GitOps export artifacts (recommendation ConfigMaps).
// This completes the CLI side of the export story (#145/#146) with last-updated visibility
// that is not present in AttunePolicy status.
func printExportList(ctx context.Context, dynClient dynamic.Interface, namespace string, allNamespaces bool) error {
	effectiveNS := namespace
	if allNamespaces {
		effectiveNS = ""
	}

	// Track whether we've already emitted the derivation warning (only once per run).
	var warnedAboutDerivationFailure bool

	cms, err := dynClient.Resource(cmGVR).Namespace(effectiveNS).List(ctx, metav1.ListOptions{
		LabelSelector: "attune.io/policy",
	})
	if err != nil {
		if apierrors.IsForbidden(err) {
			return fmt.Errorf("insufficient RBAC permissions to list ConfigMaps (check ServiceAccount/ClusterRole)")
		}
		// ConfigMaps are a core type. NotFound here is a missing namespace,
		// not a missing Attune install. Keep the API error either way.
		if apierrors.IsNotFound(err) && effectiveNS != "" {
			return fmt.Errorf("namespace %q was not found while listing recommendation ConfigMaps (kubectl get namespace %s): %w", effectiveNS, effectiveNS, err)
		}
		return fmt.Errorf("listing recommendation ConfigMaps: %w", err)
	}

	if len(cms.Items) == 0 {
		fmt.Println("No exported recommendation ConfigMaps found.")
		fmt.Println("Tip: Policies with export.configMap enabled, including a value inherited from AttuneDefaults, create them once they have recommendations.")
		return nil
	}

	// Collect rows first so we can sort them for stable, predictable output.
	type row struct {
		ns, policy, workload, kind, contStr, last string
	}
	var rows []row

	for _, cm := range cms.Items {
		ns := cm.GetNamespace()
		name := cm.GetName()
		labels := cm.GetLabels()
		data, found, _ := unstructured.NestedStringMap(cm.Object, "data")
		if !found {
			data = map[string]string{}
		}
		// Data holds the full name; the label may be shortened (#1136).
		policy := data["policy"]
		if policy == "" {
			policy = labels["attune.io/policy"]
		}
		if policy == "" {
			policy = "-"
		}
		workload := workloadFromConfigMap(name, labels, data)
		if workload == "" {
			workload = "-"
			// Warn once per run if derivation completely failed.
			if !warnedAboutDerivationFailure {
				fmt.Fprintln(os.Stderr, "Warning: could not determine workload name for one or more ConfigMaps (missing attune.io/workload label). Showing '-' for affected rows.")
				warnedAboutDerivationFailure = true
			}
		}
		kind := data["kind"]
		if kind == "" {
			kind = "-"
		}
		last := data["last-updated"]
		if last == "" {
			last = "-"
		}
		// Count unique containers by looking for any key starting with "<container>."
		// (either cpu-request or memory-request). This is more robust than only
		// counting .cpu-request.
		seenContainers := make(map[string]struct{})
		for k := range data {
			if idx := strings.Index(k, "."); idx > 0 {
				prefix := k[:idx]
				if strings.HasSuffix(k, ".cpu-request") || strings.HasSuffix(k, ".memory-request") {
					seenContainers[prefix] = struct{}{}
				}
			}
		}
		containerCount := len(seenContainers)
		contStr := "-"
		if containerCount > 0 {
			contStr = fmt.Sprintf("%d", containerCount)
		}

		rows = append(rows, row{ns, policy, workload, kind, contStr, last})
	}

	// Sort for deterministic, user-friendly output (namespace → policy → workload)
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].ns != rows[j].ns {
			return rows[i].ns < rows[j].ns
		}
		if rows[i].policy != rows[j].policy {
			return rows[i].policy < rows[j].policy
		}
		return rows[i].workload < rows[j].workload
	})

	w := tabwriter.NewWriter(os.Stdout, 0, 4, 3, ' ', 0)
	fmt.Fprintln(w, "NAMESPACE\tPOLICY\tWORKLOAD\tKIND\tCONTAINERS\tLAST UPDATED")

	for _, r := range rows {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", r.ns, r.policy, r.workload, r.kind, r.contStr, r.last)
	}

	if err := w.Flush(); err != nil {
		fmt.Fprintf(os.Stderr, "Error flushing output: %v\n", err)
	}

	fmt.Fprintln(os.Stderr, "\nThese ConfigMaps are the GitOps handoff (ArgoCD/Flux consume them for resource patches).")
	fmt.Fprintln(os.Stderr, "Workload names are taken from labels when present (most reliable).")
	fmt.Fprintln(os.Stderr, "Run 'kubectl attune recommendations' for the status view (equivalent except in Observe mode).")
	fmt.Fprintln(os.Stderr, "Full per-container values: kubectl get cm <name> -o yaml")

	return nil
}

// workloadFromConfigMap extracts the workload name, preferring explicit data
// or labels set by the operator, then falling back to a best-effort derivation
// from the conventional ConfigMap name (<policy>-<workload>-recommendations).
// This is more robust than pure name parsing when policy or workload names
// contain hyphens.
func workloadFromConfigMap(name string, labels, data map[string]string) string {
	if data != nil {
		if w := data["workload"]; w != "" {
			return w
		}
	}
	if labels != nil {
		if w := labels["attune.io/workload"]; w != "" {
			return w
		}
	}

	// Fallback: derive from name. This is best-effort only.
	// We try to strip the known suffix first, then the policy prefix if present.
	workload := strings.TrimSuffix(name, "-recommendations")

	if policy := labels["attune.io/policy"]; policy != "" {
		workload = strings.TrimPrefix(workload, policy+"-")
	}

	// If after stripping we ended up with something that looks like the
	// original name or is empty, treat it as unparseable.
	if workload == "" || workload == name {
		return ""
	}

	return workload
}

func printExplain(ctx context.Context, dynClient dynamic.Interface, namespace, policyName string) {
	printExplainCaps(ctx, dynClient, namespace, policyName, nil)
}

func printExplainCaps(ctx context.Context, dynClient dynamic.Interface, namespace, policyName string, caps *cluster.Capabilities) {
	if namespace == "" {
		fmt.Fprintln(os.Stderr, "Error: explain requires a single namespace. Use -n or --namespace.")
		os.Exit(1)
	}

	item, err := dynClient.Resource(gvr).Namespace(namespace).Get(ctx, policyName, metav1.GetOptions{})
	if err != nil {
		exitPolicyGet(namespace, policyName, err)
	}

	selected, err := fetchSelectedDefaults(ctx, dynClient, namespace)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error resolving effective values for %s/%s: %v\n", namespace, policyName, err)
		os.Exit(1)
	}
	effective, err := resolveEffectivePolicy(item, selected)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error resolving effective values for %s/%s: %v\n", namespace, policyName, err)
		os.Exit(1)
	}

	recs, found, _ := unstructured.NestedSlice(item.Object, "status", "recommendations")
	if !found || len(recs) == 0 {
		if policyShowsReadyFailure(*item) {
			_, reason, msg := readyConditionFields(*item)
			if reason == "" {
				reason = policyReadyReason(*item)
			}
			if msg == "" {
				msg = reason
			}
			fmt.Printf("%s/%s has no recommendations (%s): %s\n", namespace, policyName, reason, msg)
		} else {
			fmt.Printf("%s/%s has no recommendations yet (%s).\n", namespace, policyName, policyReadyReason(*item))
		}
		printEffectivePolicySummary(*item, effective, selected)
		printResizePreemptionNote(effective, caps)
		printLimitedSwapNote(caps)
		printReadyFailureWarnings([]unstructured.Unstructured{*item})
		return
	}

	fmt.Printf("Policy: %s/%s\n", namespace, policyName)
	printReadyFailureWarnings([]unstructured.Unstructured{*item})
	printEffectivePolicySummary(*item, effective, selected)
	printResizePreemptionNote(effective, caps)
	printLimitedSwapNote(caps)
	for _, r := range recs {
		rec, ok := r.(map[string]interface{})
		if !ok {
			continue
		}
		workload, _ := rec["workload"].(string)
		fmt.Printf("\nWorkload: %s\n", workload)
		if recStale(rec) {
			fmt.Printf("  stale (no fresh Prometheus data; last-known status is kept; apply paths skip until fresh data: resize, boost, initial sizing, template persist, export rewrite, GitOps, preview/diff/wizard)\n")
		}
		containers, _ := rec["containers"].([]interface{})
		for _, c := range containers {
			cont, ok := c.(map[string]interface{})
			if !ok {
				continue
			}
			name, _ := cont["name"].(string)
			confidence, _ := cont["confidence"].(float64)
			current, _ := cont["current"].(map[string]interface{})
			recommended, _ := cont["recommended"].(map[string]interface{})
			explanation, _ := cont["explanation"].(map[string]interface{})

			fmt.Printf("  Container: %s\n", name)
			fmt.Printf("    Confidence: %.1f%%\n", confidence*100)
			printResourceExplanation("CPU", current, recommended, explanation)
			printResourceExplanation("Memory", current, recommended, explanation)
		}
	}
}

func resolveEffectivePolicy(item *unstructured.Unstructured, selected selectedDefaults) (*attunev1alpha1.AttunePolicy, error) {
	effective := &attunev1alpha1.AttunePolicy{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(item.Object, effective); err != nil {
		return nil, err
	}
	mergeDefaultsIntoPolicy(effective, selected.defaults)
	applyBuiltInDefaults(effective)
	return effective, nil
}

func fetchSelectedDefaults(ctx context.Context, dynClient dynamic.Interface, namespace string) (selectedDefaults, error) {
	namespaceDefaults, err := fetchSingleDefaults(ctx, dynClient, namespaceDefaultsGVR, namespace)
	if err != nil {
		return selectedDefaults{}, fmt.Errorf("listing AttuneNamespaceDefaults in %s: %w", namespace, err)
	}

	clusterDefaults, err := fetchSingleDefaults(ctx, dynClient, defaultsGVR, "")
	if err != nil {
		return selectedDefaults{}, fmt.Errorf("listing AttuneDefaults: %w", err)
	}

	// Match controller fetchDefaults: 3-tier merge when both layers exist.
	combined := pkgdefaults.CombineDefaultsLayers(clusterDefaults, namespaceDefaults)
	if combined == nil {
		return selectedDefaults{source: sourceBuiltIn}, nil
	}
	source := sourceCluster
	if namespaceDefaults != nil && clusterDefaults != nil {
		source = sourceMergedDefaults
	} else if namespaceDefaults != nil {
		source = sourceNamespace
	}
	return selectedDefaults{
		defaults:  combined,
		source:    source,
		namespace: namespaceDefaults,
		cluster:   clusterDefaults,
	}, nil
}

func fetchSingleDefaults(ctx context.Context, dynClient dynamic.Interface, resource schema.GroupVersionResource, namespace string) (*attunev1alpha1.AttuneDefaults, error) {
	var (
		list *unstructured.UnstructuredList
		err  error
	)
	if namespace != "" {
		list, err = dynClient.Resource(resource).Namespace(namespace).List(ctx, metav1.ListOptions{})
	} else {
		list, err = dynClient.Resource(resource).List(ctx, metav1.ListOptions{})
	}
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(list.Items) == 0 {
		return nil, nil
	}

	selected := &list.Items[0]
	for i := 1; i < len(list.Items); i++ {
		if list.Items[i].GetName() < selected.GetName() {
			selected = &list.Items[i]
		}
	}

	defaults := &attunev1alpha1.AttuneDefaults{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(selected.Object, defaults); err != nil {
		return nil, err
	}
	return defaults, nil
}

func printResizePreemptionNote(effective *attunev1alpha1.AttunePolicy, caps *cluster.Capabilities) {
	if effective == nil || caps == nil || !caps.SchedulerResizePreemption {
		return
	}
	if pkgdefaults.AllowResizePreemption(effective.Spec.UpdateStrategy) {
		return
	}
	fmt.Println("Increases that the kubelet defers are reverted so other pods are not preempted.")
}

func printLimitedSwapNote(caps *cluster.Capabilities) {
	if !kubernetesAtLeast138(caps) {
		return
	}
	fmt.Println("A pod whose pod-level memory request equals its limit gets no swap for the pod or any container on nodes with swapBehavior LimitedSwap. Guaranteed envelopes are that shape. Attune does not inspect node swap.")
}

func printEffectivePolicySummary(item unstructured.Unstructured, effective *attunev1alpha1.AttunePolicy, selected selectedDefaults) {
	if effective == nil {
		return
	}

	var metricsDefaults *attunev1alpha1.MetricsSource
	var updateDefaults *attunev1alpha1.UpdateStrategy
	if selected.defaults != nil {
		metricsDefaults = selected.defaults.Spec.MetricsSource
		updateDefaults = selected.defaults.Spec.UpdateStrategy
	}

	fmt.Println("Effective values:")
	printEffectiveField("Type", getNestedString(item, "spec", "updateStrategy", "type"), string(effective.Spec.UpdateStrategy.Type), selected, updateDefaults != nil && updateDefaults.Type != "")
	printEffectiveField("Cooldown", getNestedString(item, "spec", "updateStrategy", "cooldown"), effectiveCooldown(effective), selected, updateDefaults != nil && updateDefaults.Cooldown != nil)
	printHPATargetBounds(item, effective.Spec.UpdateStrategy, updateDefaults, selected)
	printEffectiveField("Query step", getNestedString(item, "spec", "metricsSource", "queryStep"), formatDurationPtr(effective.Spec.MetricsSource.QueryStep), selected, metricsDefaults != nil && metricsDefaults.QueryStep != nil)
	providerConfigured := metricsProviderConfigured(item)
	providerEffective := metricsProviderLabel(effective.Spec.MetricsSource)
	providerInherited := metricsDefaults != nil && providerConfigured == unsetValue &&
		(metricsDefaults.Prometheus != nil || metricsDefaults.Datadog != nil ||
			metricsDefaults.CloudWatch != nil || metricsDefaults.VPA != nil)
	printEffectiveField("Metrics source", providerConfigured, providerEffective, selected, providerInherited)
	if cw := effective.Spec.MetricsSource.CloudWatch; cw != nil {
		unit := cw.CPUUnit
		if unit == "" {
			unit = attunev1alpha1.DefaultCloudWatchCPUUnit
		}
		cpuUnitInherited := providerConfigured == unsetValue &&
			metricsDefaults != nil && metricsDefaults.CloudWatch != nil &&
			metricsDefaults.CloudWatch.CPUUnit != ""
		printEffectiveField("CloudWatch CPU unit", getNestedString(item, "spec", "metricsSource", "cloudwatch", "cpuUnit"), unit, selected, cpuUnitInherited)
	}
	if prom := effective.Spec.MetricsSource.Prometheus; prom != nil && prom.SigV4 != nil {
		configuredRegion := getNestedString(item, "spec", "metricsSource", "prometheus", "sigv4", "region")
		printEffectiveField("Prometheus SigV4 region", configuredRegion, prom.SigV4.Region, selected, configuredRegion == "" && selected.defaults != nil)
		if prom.SigV4.RoleARN != "" {
			configuredRole := getNestedString(item, "spec", "metricsSource", "prometheus", "sigv4", "roleArn")
			printEffectiveField("Prometheus SigV4 role ARN", configuredRole, prom.SigV4.RoleARN, selected, configuredRole == "" && selected.defaults != nil)
		}
	}
	printEffectiveField("Minimum data points", formatInt64Ptr(rawInt64Field(item, "spec", "metricsSource", "minimumDataPoints")), formatInt32Ptr(effective.Spec.MetricsSource.MinimumDataPoints), selected, metricsDefaults != nil && metricsDefaults.MinimumDataPoints != nil)
	printEffectiveField("Paused", formatBoolField(item, "spec", "paused"), formatBoolPtr(effective.Spec.Paused), selected, false)
	printEffectiveField("Weight", formatInt64Field(item, "spec", "weight"), formatInt32Val(effective.Spec.Weight), selected, false)
	rpConfigured := getNestedString(item, "spec", "runtimeProfile")
	rpEffective := effective.Spec.RuntimeProfile
	if rpEffective == "" {
		rpEffective = "generic"
	}
	printEffectiveField("Runtime profile", rpConfigured, rpEffective, selected, false)
	knownInherited := selected.defaults != nil && selected.defaults.Spec.ExcludeKnownSidecars != nil
	printEffectiveField("Exclude known sidecars", formatBoolField(item, "spec", "excludeKnownSidecars"), formatBoolPtr(effective.Spec.ExcludeKnownSidecars), selected, knownInherited)
	effectiveExclude := pkgdefaults.EffectiveExcludedContainers(effective)
	if len(effectiveExclude) > 0 {
		names := make([]string, 0, len(effectiveExclude))
		for name := range effectiveExclude {
			names = append(names, name)
		}
		sort.Strings(names)
		configuredList, found, _ := unstructured.NestedStringSlice(item.Object, "spec", "excludedContainers")
		configured := unsetValue
		if found && len(configuredList) > 0 {
			configured = strings.Join(configuredList, ", ")
		}
		printEffectiveField("Excluded containers (effective)", configured, strings.Join(names, ", "), selected, false)
	}
	printEffectiveField("Resize method", getNestedString(item, "spec", "updateStrategy", "resizeMethod"), string(effective.Spec.UpdateStrategy.ResizeMethod), selected, updateDefaults != nil && updateDefaults.ResizeMethod != "")
	obsConfigured := getNestedString(item, "spec", "updateStrategy", "safetyObservationPeriod")
	if obsConfigured == "" {
		obsConfigured = getNestedString(item, "spec", "updateStrategy", "canary", "observationPeriod")
	}
	printEffectiveField("Observation period", obsConfigured, effectiveObservationPeriod(effective), selected, updateDefaults != nil && updateDefaults.SafetyObservationPeriod != nil)
	printEffectiveField("Auto revert", formatBoolField(item, "spec", "updateStrategy", "autoRevert"), formatBoolPtr(effective.Spec.UpdateStrategy.AutoRevert), selected, updateDefaults != nil && updateDefaults.AutoRevert != nil)
	allowPreempt := "false"
	if pkgdefaults.AllowResizePreemption(effective.Spec.UpdateStrategy) {
		allowPreempt = "true"
	}
	printEffectiveField("Allow resize preemption", formatBoolField(item, "spec", "updateStrategy", "allowResizePreemption"), allowPreempt, selected, updateDefaults != nil && updateDefaults.AllowResizePreemption != nil)
	if effective.Spec.UpdateStrategy.TemplatePersistence != nil && effective.Spec.UpdateStrategy.TemplatePersistence.Enabled != nil {
		printEffectiveField("Template persistence", formatBoolField(item, "spec", "updateStrategy", "templatePersistence", "enabled"), formatBoolPtr(effective.Spec.UpdateStrategy.TemplatePersistence.Enabled), selected, updateDefaults != nil && updateDefaults.TemplatePersistence != nil)
		when := string(effective.Spec.UpdateStrategy.TemplatePersistence.When)
		if when == "" {
			when = string(attunev1alpha1.TemplatePersistenceAfterSuccessfulResize)
		}
		printEffectiveField("Template persistence when", getNestedString(item, "spec", "updateStrategy", "templatePersistence", "when"), when, selected, false)
	}
	printEffectiveField("Initial sizing", formatBoolField(item, "spec", "updateStrategy", "initialSizing"), formatBoolPtr(effective.Spec.UpdateStrategy.InitialSizing), selected, updateDefaults != nil && updateDefaults.InitialSizing != nil)
	printEffectiveField("Max concurrent resizes", formatInt64Field(item, "spec", "updateStrategy", "maxConcurrentResizes"), formatInt32Val(effective.Spec.UpdateStrategy.MaxConcurrentResizes), selected, updateDefaults != nil && updateDefaults.MaxConcurrentResizes != 0)
	maxStatusRecs := formatInt32Ptr(effective.Spec.UpdateStrategy.MaxStatusRecommendations)
	if maxStatusRecs == "" {
		maxStatusRecs = strconv.FormatInt(int64(attunev1alpha1.DefaultMaxStatusRecommendations), 10)
	}
	printEffectiveField("Max status recommendations", formatInt64Ptr(rawInt64Field(item, "spec", "updateStrategy", "maxStatusRecommendations")), maxStatusRecs, selected, updateDefaults != nil && updateDefaults.MaxStatusRecommendations != nil)
	includeExpl := formatBoolPtr(effective.Spec.UpdateStrategy.IncludeExplanationsInStatus)
	if includeExpl == "" {
		includeExpl = strconv.FormatBool(attunev1alpha1.DefaultIncludeExplanationsInStatus)
	}
	printEffectiveField("Include explanations in status", formatBoolField(item, "spec", "updateStrategy", "includeExplanationsInStatus"), includeExpl, selected, updateDefaults != nil && updateDefaults.IncludeExplanationsInStatus != nil)
	var costPricing *attunev1alpha1.CostPricing
	if selected.defaults != nil {
		costPricing = selected.defaults.Spec.CostPricing
	}
	cpuPrice := "0.031"
	cpuPriceInherited := false
	if costPricing != nil && costPricing.CPUPerCoreHour != "" {
		cpuPrice = costPricing.CPUPerCoreHour
		cpuPriceInherited = true
	}
	memPrice := "0.004"
	memPriceInherited := false
	if costPricing != nil && costPricing.MemoryPerGiBHour != "" {
		memPrice = costPricing.MemoryPerGiBHour
		memPriceInherited = true
	}
	printEffectiveField("CPU per core-hour", "", cpuPrice, selected, cpuPriceInherited)
	printEffectiveField("Memory per GiB-hour", "", memPrice, selected, memPriceInherited)
	printEffectiveField("History window", getNestedString(item, "spec", "metricsSource", "historyWindow"), formatDurationPtr(effective.Spec.MetricsSource.HistoryWindow), selected, metricsDefaults != nil && metricsDefaults.HistoryWindow != nil)
	printEffectiveField("Rate window", getNestedString(item, "spec", "metricsSource", "rateWindow"), formatDurationPtr(effective.Spec.MetricsSource.RateWindow), selected, metricsDefaults != nil && metricsDefaults.RateWindow != nil)
	cpuRecording := effective.Spec.MetricsSource.CPURecordingMetric
	if cpuRecording == "" {
		cpuRecording = "none"
	}
	printEffectiveField(
		"CPU recording metric",
		getNestedString(item, "spec", "metricsSource", "cpuRecordingMetric"),
		cpuRecording,
		selected,
		cpuRecording != "none" && metricsDefaults != nil && metricsDefaults.CPURecordingMetric != "",
	)
	memRecording := effective.Spec.MetricsSource.MemoryRecordingMetric
	if memRecording == "" {
		memRecording = "none"
	}
	printEffectiveField(
		"Memory recording metric",
		getNestedString(item, "spec", "metricsSource", "memoryRecordingMetric"),
		memRecording,
		selected,
		memRecording != "none" && metricsDefaults != nil && metricsDefaults.MemoryRecordingMetric != "",
	)
	podAggEffective := effective.Spec.MetricsSource.PodAggregation
	if podAggEffective == "" {
		podAggEffective = attunev1alpha1.DefaultPodAggregation
	}
	printEffectiveField("Pod aggregation", getNestedString(item, "spec", "metricsSource", "podAggregation"), podAggEffective, selected, metricsDefaults != nil && metricsDefaults.PodAggregation != "")
	printEffectiveField("Max total CPU increase", getNestedString(item, "spec", "updateStrategy", "maxTotalCpuIncrease"), formatQuantityPtr(effective.Spec.UpdateStrategy.MaxTotalCPUIncrease), selected, updateDefaults != nil && updateDefaults.MaxTotalCPUIncrease != nil)
	printEffectiveField("Max total memory increase", getNestedString(item, "spec", "updateStrategy", "maxTotalMemoryIncrease"), formatQuantityPtr(effective.Spec.UpdateStrategy.MaxTotalMemoryIncrease), selected, updateDefaults != nil && updateDefaults.MaxTotalMemoryIncrease != nil)
	printEffectiveField("Max CPU increase per minute", getNestedString(item, "spec", "updateStrategy", "maxCpuIncreasePerMinute"), formatQuantityPtr(effective.Spec.UpdateStrategy.MaxCPUIncreasePerMinute), selected, updateDefaults != nil && updateDefaults.MaxCPUIncreasePerMinute != nil)
	printEffectiveField("Max memory increase per minute", getNestedString(item, "spec", "updateStrategy", "maxMemoryIncreasePerMinute"), formatQuantityPtr(effective.Spec.UpdateStrategy.MaxMemoryIncreasePerMinute), selected, updateDefaults != nil && updateDefaults.MaxMemoryIncreasePerMinute != nil)

	// Export awareness in explain (full support for #145/#146)
	exportConfigured := ""
	if getNestedBool(item, "spec", "updateStrategy", "export", "configMap") {
		exportConfigured = "true"
	}
	exportEffective := ""
	if effective.Spec.UpdateStrategy.Export.ConfigMapEnabled() {
		exportEffective = "ConfigMap"
	}
	printEffectiveField("Export", exportConfigured, exportEffective, selected, updateDefaults != nil && updateDefaults.Export.ConfigMapEnabled())

	// GitOps pull request automation (opt-in Phase B)
	prConfigured := ""
	if getNestedBool(item, "spec", "updateStrategy", "export", "pullRequest", "enabled") {
		prConfigured = "true"
	}
	prEffective := ""
	if effective.Spec.UpdateStrategy.Export != nil &&
		effective.Spec.UpdateStrategy.Export.PullRequest != nil &&
		effective.Spec.UpdateStrategy.Export.PullRequest.Enabled != nil &&
		*effective.Spec.UpdateStrategy.Export.PullRequest.Enabled {
		pr := effective.Spec.UpdateStrategy.Export.PullRequest
		provider := pr.Provider
		if provider == "" {
			provider = "github"
		}
		repo := pr.Repository
		if repo == "" {
			repo = "(repository required)"
		}
		mode := "live"
		if pr.DryRun != nil && *pr.DryRun {
			mode = "dry-run"
		}
		prEffective = fmt.Sprintf("%s %s (%s)", provider, repo, mode)
	}
	printEffectiveField("GitOps PR", prConfigured, prEffective, selected, false)
	if url := getNestedString(item, "status", "gitopsPR", "url"); url != "" {
		printEffectiveField("GitOps PR URL", "", url, selected, false)
	}
	if fp := getNestedString(item, "status", "gitopsPR", "driftFingerprint"); fp != "" {
		printEffectiveField("GitOps PR fingerprint", "", fp, selected, false)
	}

	// Schedule window display
	if sched := effective.Spec.UpdateStrategy.Schedule; sched != nil {
		tz := sched.Timezone
		if tz == "" {
			tz = "UTC"
		}
		schedParts := []string{"tz=" + tz}
		if len(sched.DaysOfWeek) > 0 {
			schedParts = append(schedParts, "days="+strings.Join(sched.DaysOfWeek, ","))
		}
		for _, w := range sched.Windows {
			schedParts = append(schedParts, w.Start+"-"+w.End)
		}
		printEffectiveField("Schedule", getNestedString(item, "spec", "updateStrategy", "schedule", "timezone"), strings.Join(schedParts, " "), selected, updateDefaults != nil && updateDefaults.Schedule != nil)
	}

	// Canary config display
	if canary := effective.Spec.UpdateStrategy.Canary; canary != nil {
		canaryDesc := fmt.Sprintf("%d%% for %s (autoPromote=%v)", canary.Percentage, canary.ObservationPeriod.Duration.String(), canary.AutoPromote)
		printEffectiveField("Canary", configuredCanaryPercentage(item), canaryDesc, selected, updateDefaults != nil && updateDefaults.Canary != nil)
	}

	// SLO guardrails display
	if len(effective.Spec.UpdateStrategy.SLOGuardrails) > 0 {
		fmt.Printf("  SLO guardrails: %d configured\n", len(effective.Spec.UpdateStrategy.SLOGuardrails))
		for _, g := range effective.Spec.UpdateStrategy.SLOGuardrails {
			evalWindow := "5m0s"
			if g.EvaluationWindow != nil {
				evalWindow = g.EvaluationWindow.Duration.String()
			}
			fmt.Printf("    %s: %s %s %s (window: %s)\n", g.Name, g.Comparison, g.Threshold, g.Query, evalWindow)
		}
	}

	var cpuDefaults, memDefaults *attunev1alpha1.ResourceConfig
	if selected.defaults != nil {
		cpuDefaults = selected.defaults.Spec.CPU
		memDefaults = selected.defaults.Spec.Memory
	}

	fmt.Println("  CPU:")
	printEffectiveField("  Percentile", formatInt64Field(item, "spec", "cpu", "percentile"), formatInt32Val(effective.Spec.CPU.Percentile), selected, cpuDefaults != nil && cpuDefaults.Percentile != 0)
	printEffectiveField("  Overhead", getNestedString(item, "spec", "cpu", "overhead"), effective.Spec.CPU.Overhead, selected, cpuDefaults != nil && cpuDefaults.Overhead != "")
	printEffectiveField("  Min allowed", getNestedString(item, "spec", "cpu", "minAllowed"), formatQuantityPtr(effective.Spec.CPU.MinAllowed), selected, cpuDefaults != nil && cpuDefaults.MinAllowed != nil)
	printEffectiveField("  Max allowed", getNestedString(item, "spec", "cpu", "maxAllowed"), formatQuantityPtr(effective.Spec.CPU.MaxAllowed), selected, cpuDefaults != nil && cpuDefaults.MaxAllowed != nil)
	printEffectiveField("  Controlled values", getNestedString(item, "spec", "cpu", "controlledValues"), formatStringPtr(effective.Spec.CPU.ControlledValues), selected, cpuDefaults != nil && cpuDefaults.ControlledValues != nil)
	printEffectiveField("  Limit multiplier", getNestedString(item, "spec", "cpu", "limitMultiplier"), formatStringPtr(effective.Spec.CPU.LimitMultiplier), selected, cpuDefaults != nil && cpuDefaults.LimitMultiplier != nil && *cpuDefaults.LimitMultiplier != "")
	printEffectiveField("  Allow decrease", formatBoolField(item, "spec", "cpu", "allowDecrease"), formatBoolPtr(effective.Spec.CPU.AllowDecrease), selected, cpuDefaults != nil && cpuDefaults.AllowDecrease != nil)
	printEffectiveField("  Burst sensitivity", getNestedString(item, "spec", "cpu", "burstSensitivity"), formatStringPtr(effective.Spec.CPU.BurstSensitivity), selected, cpuDefaults != nil && cpuDefaults.BurstSensitivity != nil)
	printEffectiveField("  Max change", formatPercentInt64Ptr(rawInt64Field(item, "spec", "cpu", "maxChangePercent")), formatPercentPtr(effective.Spec.CPU.MaxChangePercent), selected, cpuDefaults != nil && cpuDefaults.MaxChangePercent != nil)
	printEffectiveField("  Max increase", formatPercentInt64Ptr(rawInt64Field(item, "spec", "cpu", "maxIncreasePercent")), formatPercentPtr(effective.Spec.CPU.MaxIncreasePercent), selected, cpuDefaults != nil && cpuDefaults.MaxIncreasePercent != nil)
	printEffectiveField("  Max decrease", formatPercentInt64Ptr(rawInt64Field(item, "spec", "cpu", "maxDecreasePercent")), formatPercentPtr(effective.Spec.CPU.MaxDecreasePercent), selected, cpuDefaults != nil && cpuDefaults.MaxDecreasePercent != nil)
	if effective.Spec.CPU.StartupBoost != nil {
		configuredBoost := ""
		if m := getNestedString(item, "spec", "cpu", "startupBoost", "multiplier"); m != "" {
			configuredBoost = m + "x for " + getNestedString(item, "spec", "cpu", "startupBoost", "duration")
		}
		effectiveBoost := effective.Spec.CPU.StartupBoost.Multiplier + "x for " + effective.Spec.CPU.StartupBoost.Duration.Duration.String()
		printEffectiveField("  Startup boost", configuredBoost, effectiveBoost, selected, cpuDefaults != nil && cpuDefaults.StartupBoost != nil)
		configuredExclude := formatBoolField(item, "spec", "cpu", "startupBoost", "excludeFromHistory")
		effectiveExclude := "false"
		if flag := effective.Spec.CPU.StartupBoost.ExcludeFromHistory; flag != nil && *flag {
			effectiveExclude = "true"
		}
		// Nil is not filled by ApplyBuiltInDefaults. A boost on the policy
		// with the bool omitted is the policy's own unset, not a built-in.
		// Inheritance applies only when the policy omitted startupBoost and
		// AttuneDefaults supplied the object.
		policyHasBoost := configuredBoost != ""
		boostFromDefaults := !policyHasBoost && cpuDefaults != nil && cpuDefaults.StartupBoost != nil
		if configuredExclude == "" && policyHasBoost {
			fmt.Printf("  %s: %s (source: %s, configured: %s)\n",
				"  Exclude from history", effectiveExclude, sourcePolicy, unsetValue)
		} else {
			printEffectiveField("  Exclude from history", configuredExclude, effectiveExclude, selected, boostFromDefaults)
		}
	}
	var cpuSurge *attunev1alpha1.Surge
	if cpuDefaults != nil {
		cpuSurge = cpuDefaults.Surge
	}
	printSurgeFields(item, "cpu", effective.Spec.CPU.Surge, cpuSurge, selected)

	fmt.Println("  Memory:")
	printEffectiveField("  Percentile", formatInt64Field(item, "spec", "memory", "percentile"), formatInt32Val(effective.Spec.Memory.Percentile), selected, memDefaults != nil && memDefaults.Percentile != 0)
	overheadConfigured := getNestedString(item, "spec", "memory", "overhead")
	if overheadConfigured == "" && pkgdefaults.RuntimeProfileFillsOverhead(effective.Spec.RuntimeProfile) {
		printRuntimeProfileField("  Overhead", effective.Spec.Memory.Overhead, effective.Spec.RuntimeProfile)
	} else {
		printEffectiveField("  Overhead", overheadConfigured, effective.Spec.Memory.Overhead, selected, memDefaults != nil && memDefaults.Overhead != "")
	}
	printEffectiveField("  Min allowed", getNestedString(item, "spec", "memory", "minAllowed"), formatQuantityPtr(effective.Spec.Memory.MinAllowed), selected, memDefaults != nil && memDefaults.MinAllowed != nil)
	printEffectiveField("  Max allowed", getNestedString(item, "spec", "memory", "maxAllowed"), formatQuantityPtr(effective.Spec.Memory.MaxAllowed), selected, memDefaults != nil && memDefaults.MaxAllowed != nil)
	printEffectiveField("  Controlled values", getNestedString(item, "spec", "memory", "controlledValues"), formatStringPtr(effective.Spec.Memory.ControlledValues), selected, memDefaults != nil && memDefaults.ControlledValues != nil)
	printEffectiveField("  Limit multiplier", getNestedString(item, "spec", "memory", "limitMultiplier"), formatStringPtr(effective.Spec.Memory.LimitMultiplier), selected, memDefaults != nil && memDefaults.LimitMultiplier != nil && *memDefaults.LimitMultiplier != "")
	allowConfigured := formatBoolField(item, "spec", "memory", "allowDecrease")
	if allowConfigured == "" && pkgdefaults.RuntimeProfileFillsAllowDecrease(effective.Spec.RuntimeProfile) {
		printRuntimeProfileField("  Allow decrease", formatBoolPtr(effective.Spec.Memory.AllowDecrease), effective.Spec.RuntimeProfile)
	} else {
		printEffectiveField("  Allow decrease", allowConfigured, formatBoolPtr(effective.Spec.Memory.AllowDecrease), selected, memDefaults != nil && memDefaults.AllowDecrease != nil)
	}
	printEffectiveField("  Burst sensitivity", getNestedString(item, "spec", "memory", "burstSensitivity"), formatStringPtr(effective.Spec.Memory.BurstSensitivity), selected, memDefaults != nil && memDefaults.BurstSensitivity != nil)
	printEffectiveField("  Max change", formatPercentInt64Ptr(rawInt64Field(item, "spec", "memory", "maxChangePercent")), formatPercentPtr(effective.Spec.Memory.MaxChangePercent), selected, memDefaults != nil && memDefaults.MaxChangePercent != nil)
	printEffectiveField("  Max increase", formatPercentInt64Ptr(rawInt64Field(item, "spec", "memory", "maxIncreasePercent")), formatPercentPtr(effective.Spec.Memory.MaxIncreasePercent), selected, memDefaults != nil && memDefaults.MaxIncreasePercent != nil)
	printEffectiveField("  Max decrease", formatPercentInt64Ptr(rawInt64Field(item, "spec", "memory", "maxDecreasePercent")), formatPercentPtr(effective.Spec.Memory.MaxDecreasePercent), selected, memDefaults != nil && memDefaults.MaxDecreasePercent != nil)
	printEffectiveField("  Decrease usage margin", formatPercentInt64Ptr(rawInt64Field(item, "spec", "memory", "decreaseUsageMarginPercent")), formatPercentPtr(effective.Spec.Memory.DecreaseUsageMarginPercent), selected, memDefaults != nil && memDefaults.DecreaseUsageMarginPercent != nil)
	printEffectiveField("  Memory from CPU ratio", getNestedString(item, "spec", "memory", "memoryFromCpuRatio"), formatStringPtr(effective.Spec.Memory.MemoryFromCPURatio), selected, memDefaults != nil && memDefaults.MemoryFromCPURatio != nil)
	var memSurge *attunev1alpha1.Surge
	if memDefaults != nil {
		memSurge = memDefaults.Surge
	}
	printSurgeFields(item, "memory", effective.Spec.Memory.Surge, memSurge, selected)
	// A nil block stays off and prints nothing. Nil inners show the
	// built-in default because ApplyBuiltInDefaults fills them when the
	// block is set. This printer does not fill the block itself.
	if bump := effective.Spec.Memory.OOMBump; bump != nil {
		ratio := attunev1alpha1.DefaultOOMBumpRatio
		if bump.Ratio != nil && *bump.Ratio != "" {
			ratio = *bump.Ratio
		}
		minBump := attunev1alpha1.DefaultOOMBumpMinBump.String()
		if bump.MinBump != nil {
			minBump = bump.MinBump.String()
		}
		maxBumps := strconv.FormatInt(int64(attunev1alpha1.DefaultOOMBumpMaxBumps), 10)
		if bump.MaxBumps != nil {
			maxBumps = strconv.FormatInt(int64(*bump.MaxBumps), 10)
		}
		hold := attunev1alpha1.DefaultOOMBumpHold.String()
		if bump.Hold != nil && bump.Hold.Duration > 0 {
			hold = bump.Hold.Duration.String()
		}
		defaultsBump := memDefaults != nil && memDefaults.OOMBump != nil
		printEffectiveField("  OOM bump ratio", getNestedString(item, "spec", "memory", "oomBump", "ratio"), ratio, selected, defaultsBump && memDefaults.OOMBump.Ratio != nil)
		printEffectiveField("  OOM bump min bump", getNestedString(item, "spec", "memory", "oomBump", "minBump"), minBump, selected, defaultsBump && memDefaults.OOMBump.MinBump != nil)
		printEffectiveField("  OOM bump max bumps", formatInt64Field(item, "spec", "memory", "oomBump", "maxBumps"), maxBumps, selected, defaultsBump && memDefaults.OOMBump.MaxBumps != nil)
		printEffectiveField("  OOM bump hold", getNestedString(item, "spec", "memory", "oomBump", "hold"), hold, selected, defaultsBump && memDefaults.OOMBump.Hold != nil)
	}

	printContainerPolicies(item, effective, selected)

	if blocked := resizeBlockedCLIReason(item); blocked != "" {
		msg := getConditionMessage(item, "ResizeBlocked")
		if msg == "" {
			msg = "ResizeBlocked=" + blocked
		}
		fmt.Printf("  Apply blocked: %s\n", msg)
	} else {
		fmt.Println("  Namespace freeze: annotate the namespace attune.io/freeze=true to skip apply.")
	}
	fmt.Println("  Pending safety revert still runs.")

	// Pure export / GitOps mode note (makes the recommended workflow first-class in CLI)
	if effective.Spec.UpdateStrategy.Export.ConfigMapEnabled() {
		mode := effective.Spec.UpdateStrategy.Type
		fmt.Println()
		if mode == attunev1alpha1.UpdateTypeRecommend || mode == attunev1alpha1.UpdateTypeObserve {
			fmt.Println("Note: This policy is in pure export (GitOps) mode. Recommendations are written to ConfigMaps named")
			fmt.Println("      <policy>-<workload>-recommendations (with attune.io/policy label). No direct pod resizes occur.")
			fmt.Println("      Consume these from ArgoCD/Flux pipelines. See docs/guides/gitops-integration.md.")
		} else {
			fmt.Printf("Note: Export to ConfigMaps is enabled alongside %s mode (resizes will occur; ConfigMaps provide additional GitOps handoff).\n", mode)
		}
	}
}

func metricsProviderLabel(ms attunev1alpha1.MetricsSource) string {
	switch {
	case ms.Datadog != nil:
		return "datadog"
	case ms.CloudWatch != nil:
		return "cloudwatch"
	case ms.VPA != nil:
		return "vpa"
	case ms.Prometheus != nil:
		return "prometheus"
	default:
		return "prometheus (auto-discover)"
	}
}

func metricsProviderConfigured(item unstructured.Unstructured) string {
	switch {
	case getNestedString(item, "spec", "metricsSource", "datadog", "site") != "" ||
		getNestedString(item, "spec", "metricsSource", "datadog", "apiKeySecretRef", "name") != "":
		return "datadog"
	case getNestedString(item, "spec", "metricsSource", "cloudwatch", "region") != "":
		return "cloudwatch"
	case getNestedString(item, "spec", "metricsSource", "vpa", "name") != "":
		return "vpa"
	case getNestedString(item, "spec", "metricsSource", "prometheus", "address") != "":
		return "prometheus"
	default:
		return unsetValue
	}
}

// printHPATargetBounds prints a line per set min or max. A nil block
// prints nothing. There is no built-in 50 or 90.
func printHPATargetBounds(item unstructured.Unstructured, strategy, defaults *attunev1alpha1.UpdateStrategy, selected selectedDefaults) {
	if strategy == nil || strategy.HPATargetBounds == nil {
		return
	}
	var defCPU, defMem *attunev1alpha1.HPATargetBound
	if defaults != nil && defaults.HPATargetBounds != nil {
		defCPU = defaults.HPATargetBounds.CPU
		defMem = defaults.HPATargetBounds.Memory
	}
	printBound := func(label, side, field string, value *int32, fromDefaults bool) {
		if value == nil {
			return
		}
		printEffectiveField(label, formatInt64Field(item, "spec", "updateStrategy", "hpaTargetBounds", side, field), formatInt32Ptr(value), selected, fromDefaults)
	}
	if cpu := strategy.HPATargetBounds.CPU; cpu != nil {
		printBound("HPA target bounds CPU min", "cpu", "min", cpu.Min, defCPU != nil && defCPU.Min != nil)
		printBound("HPA target bounds CPU max", "cpu", "max", cpu.Max, defCPU != nil && defCPU.Max != nil)
	}
	if mem := strategy.HPATargetBounds.Memory; mem != nil {
		printBound("HPA target bounds memory min", "memory", "min", mem.Min, defMem != nil && defMem.Min != nil)
		printBound("HPA target bounds memory max", "memory", "max", mem.Max, defMem != nil && defMem.Max != nil)
	}
}

// printSurgeFields prints surge inners when the block is set.
// A nil block prints nothing. ApplyBuiltInDefaults fills empty inners first.
func printSurgeFields(item unstructured.Unstructured, resourceName string, block, defaultsBlock *attunev1alpha1.Surge, selected selectedDefaults) {
	if block == nil {
		return
	}
	ratio := block.TriggerRatio
	if ratio == "" {
		ratio = attunev1alpha1.DefaultSurgeTriggerRatio
	}
	pct := strconv.FormatInt(int64(attunev1alpha1.DefaultSurgePercentile), 10)
	if block.Percentile != nil {
		pct = strconv.FormatInt(int64(*block.Percentile), 10)
	}
	window := attunev1alpha1.DefaultSurgeWindow.String()
	if block.Window != nil && block.Window.Duration > 0 {
		window = block.Window.Duration.String()
	}
	fromDefaults := defaultsBlock != nil
	printEffectiveField("  Surge trigger ratio", getNestedString(item, "spec", resourceName, "surge", "triggerRatio"), ratio, selected, fromDefaults && defaultsBlock.TriggerRatio != "")
	printEffectiveField("  Surge percentile", formatInt64Field(item, "spec", resourceName, "surge", "percentile"), pct, selected, fromDefaults && defaultsBlock.Percentile != nil)
	printEffectiveField("  Surge window", getNestedString(item, "spec", resourceName, "surge", "window"), window, selected, fromDefaults && defaultsBlock.Window != nil)
}

func printRuntimeProfileField(label, effective, profile string) {
	if effective == "" || profile == "" {
		return
	}
	fmt.Printf("  %s: %s (source: %s %s, configured: %s)\n",
		label, effective, sourceRuntimeProfile, profile, unsetValue)
}

func printEffectiveField(label, configured, effective string, selected selectedDefaults, inherited bool) {
	if effective == "" {
		return
	}

	source := sourcePolicy
	if configured == "" {
		configured = unsetValue
		source = effectiveSource(selected, inherited)
	}

	fmt.Printf("  %s: %s (source: %s, configured: %s)\n", label, effective, source, configured)
}

func effectiveSource(selected selectedDefaults, inherited bool) string {
	if inherited {
		return selected.source
	}
	return sourceBuiltIn
}

// effectiveCooldown is the wait the controller uses. A stored zero or
// negative duration is not a wait, so explain shows the 1h default. A
// positive sub-minute value is raised to 1m.
func effectiveCooldown(policy *attunev1alpha1.AttunePolicy) string {
	cd := policy.Spec.UpdateStrategy.Cooldown
	if cd == nil || cd.Duration <= 0 {
		return time.Hour.String()
	}
	if cd.Duration < time.Minute {
		return time.Minute.String()
	}
	return cd.Duration.String()
}

// effectiveObservationPeriod computes the observation period using the
// precedence: safetyObservationPeriod > canary.observationPeriod > 5m default.
// A positive sub-minute period is raised to 1m. Zero stays unset.
func effectiveObservationPeriod(policy *attunev1alpha1.AttunePolicy) string {
	if policy.Spec.UpdateStrategy.SafetyObservationPeriod != nil && policy.Spec.UpdateStrategy.SafetyObservationPeriod.Duration > 0 {
		return floorExplainMinute(policy.Spec.UpdateStrategy.SafetyObservationPeriod.Duration)
	}
	if policy.Spec.UpdateStrategy.Canary != nil && policy.Spec.UpdateStrategy.Canary.ObservationPeriod.Duration > 0 {
		return floorExplainMinute(policy.Spec.UpdateStrategy.Canary.ObservationPeriod.Duration)
	}
	return (5 * time.Minute).String()
}

func floorExplainMinute(d time.Duration) string {
	if d > 0 && d < time.Minute {
		return time.Minute.String()
	}
	return d.String()
}

func formatDurationPtr(value *metav1.Duration) string {
	if value == nil {
		return ""
	}
	return value.Duration.String()
}

func rawInt64Field(item unstructured.Unstructured, fields ...string) *int64 {
	value, found, err := unstructured.NestedInt64(item.Object, fields...)
	if err != nil || !found {
		return nil
	}
	return &value
}

func formatInt64Ptr(value *int64) string {
	if value == nil {
		return ""
	}
	return strconv.FormatInt(*value, 10)
}

func formatInt32Ptr(value *int32) string {
	if value == nil {
		return ""
	}
	return strconv.FormatInt(int64(*value), 10)
}

func formatPercentPtr(value *int32) string {
	if value == nil {
		return ""
	}
	return fmt.Sprintf("%d%%", *value)
}

func formatBoolPtr(value *bool) string {
	if value == nil {
		return ""
	}
	return strconv.FormatBool(*value)
}

func formatBoolField(obj unstructured.Unstructured, fields ...string) string {
	val, found, err := unstructured.NestedBool(obj.Object, fields...)
	if err != nil || !found {
		return ""
	}
	return strconv.FormatBool(val)
}

func formatInt64Field(obj unstructured.Unstructured, fields ...string) string {
	val, found, err := unstructured.NestedInt64(obj.Object, fields...)
	if err != nil || !found {
		return ""
	}
	return strconv.FormatInt(val, 10)
}

func printContainerPolicies(item unstructured.Unstructured, policy *attunev1alpha1.AttunePolicy, selected selectedDefaults) {
	rows := attunev1alpha1.ExplainContainerPolicies(policy)
	if len(rows) == 0 {
		return
	}
	fmt.Println("  Container policies:")
	cpuOrigin := newContainerSideOrigin(item, selected, "cpu")
	memoryOrigin := newContainerSideOrigin(item, selected, "memory")
	for _, row := range rows {
		fmt.Printf("    %s:\n", row.ContainerName)
		printContainerPolicySide("CPU", row.CPU, row.CPUSources, attunev1alpha1.DefaultCPUPercentile, cpuOrigin)
		printContainerPolicySide("Memory", row.Memory, row.MemorySources, attunev1alpha1.DefaultMemoryPercentile, memoryOrigin)
	}
}

// containerFieldOrigin is one policy-block field before a container or "*"
// overlay. policySet means the raw policy object set it. inherited is empty
// when defaults did not supply it.
type containerFieldOrigin struct {
	policySet bool
	inherited string
}

type containerSideOrigin struct {
	percentile       containerFieldOrigin
	minAllowed       containerFieldOrigin
	maxAllowed       containerFieldOrigin
	controlledValues containerFieldOrigin
}

func newContainerSideOrigin(item unstructured.Unstructured, selected selectedDefaults, side string) containerSideOrigin {
	return containerSideOrigin{
		percentile:       containerFieldOriginFor(item, selected, side, "percentile"),
		minAllowed:       containerFieldOriginFor(item, selected, side, "minAllowed"),
		maxAllowed:       containerFieldOriginFor(item, selected, side, "maxAllowed"),
		controlledValues: containerFieldOriginFor(item, selected, side, "controlledValues"),
	}
}

func containerFieldOriginFor(item unstructured.Unstructured, selected selectedDefaults, side, field string) containerFieldOrigin {
	origin := containerFieldOrigin{policySet: policySideSet(item, side, field)}
	if origin.policySet {
		return origin
	}
	origin.inherited = inheritedContainerSource(selected, side, field)
	return origin
}

func policySideSet(item unstructured.Unstructured, side, field string) bool {
	switch field {
	case "percentile":
		n, ok := nestedInt(item, "spec", side, "percentile")
		return ok && n != 0
	case "minAllowed":
		return nestedPresent(item, "spec", side, "minAllowed")
	case "maxAllowed":
		return nestedPresent(item, "spec", side, "maxAllowed")
	case "controlledValues":
		return getNestedString(item, "spec", side, "controlledValues") != ""
	default:
		return false
	}
}

func nestedPresent(obj unstructured.Unstructured, fields ...string) bool {
	val, found, err := unstructured.NestedFieldNoCopy(obj.Object, fields...)
	if err != nil || !found || val == nil {
		return false
	}
	text, ok := val.(string)
	if ok {
		return text != ""
	}
	return true
}

func nestedInt(obj unstructured.Unstructured, fields ...string) (int64, bool) {
	val, found, err := unstructured.NestedFieldNoCopy(obj.Object, fields...)
	if err != nil || !found || val == nil {
		return 0, false
	}
	switch n := val.(type) {
	case int64:
		return n, true
	case int32:
		return int64(n), true
	case int:
		return int64(n), true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return int64(n), true
	case json.Number:
		i, convErr := n.Int64()
		if convErr != nil {
			return 0, false
		}
		return i, true
	default:
		return 0, false
	}
}

// inheritedContainerSource reports the defaults layer that would fill an
// omitted policy field. Namespace wins over cluster, matching
// CombineDefaultsLayers. A combined object with no layer pointers stays
// "defaults" unless selected.source already names one layer.
func inheritedContainerSource(selected selectedDefaults, side, field string) string {
	if defaultsFieldSet(defaultsSide(selected.namespace, side), field) {
		return sourceNamespaceDefaults
	}
	if defaultsFieldSet(defaultsSide(selected.cluster, side), field) {
		return sourceClusterDefaults
	}
	if !defaultsFieldSet(defaultsSide(selected.defaults, side), field) {
		return ""
	}
	switch selected.source {
	case sourceNamespace:
		return sourceNamespaceDefaults
	case sourceCluster:
		return sourceClusterDefaults
	default:
		return sourceDefaults
	}
}

func defaultsSide(defaults *attunev1alpha1.AttuneDefaults, side string) *attunev1alpha1.ResourceConfig {
	if defaults == nil {
		return nil
	}
	if side == "cpu" {
		return defaults.Spec.CPU
	}
	return defaults.Spec.Memory
}

func defaultsFieldSet(rc *attunev1alpha1.ResourceConfig, field string) bool {
	if rc == nil {
		return false
	}
	switch field {
	case "percentile":
		return rc.Percentile != 0
	case "minAllowed":
		return rc.MinAllowed != nil
	case "maxAllowed":
		return rc.MaxAllowed != nil
	case "controlledValues":
		return rc.ControlledValues != nil && *rc.ControlledValues != ""
	default:
		return false
	}
}

func printContainerPolicySide(label string, rc attunev1alpha1.ResourceConfig, sources attunev1alpha1.ContainerPolicyFieldSources, builtinPercentile int32, origin containerSideOrigin) {
	pctValue, pctSource, pctConfigured := formatContainerPercentile(rc.Percentile, sources.Percentile, builtinPercentile, origin.percentile)
	fmt.Printf("      %s percentile: %s (source: %s, configured: %s)\n", label, pctValue, pctSource, pctConfigured)
	minValue, minSource, minConfigured := formatContainerMin(label, rc.MinAllowed, sources.MinAllowed, origin.minAllowed)
	fmt.Printf("      %s min allowed: %s (source: %s, configured: %s)\n", label, minValue, minSource, minConfigured)
	maxValue, maxSource, maxConfigured := formatContainerMax(rc.MaxAllowed, sources.MaxAllowed, origin.maxAllowed)
	fmt.Printf("      %s max allowed: %s (source: %s, configured: %s)\n", label, maxValue, maxSource, maxConfigured)
	cvValue, cvSource, cvConfigured := formatContainerControlledValues(rc.ControlledValues, sources.ControlledValues, origin.controlledValues)
	fmt.Printf("      %s controlled values: %s (source: %s, configured: %s)\n", label, cvValue, cvSource, cvConfigured)
}

func formatContainerPercentile(value int32, source attunev1alpha1.ContainerPolicySource, builtin int32, origin containerFieldOrigin) (effective, src, configured string) {
	if source == attunev1alpha1.ContainerPolicySourceContainer || source == attunev1alpha1.ContainerPolicySourceWildcard {
		shown := strconv.FormatInt(int64(value), 10)
		if value == 0 {
			return strconv.FormatInt(int64(builtin), 10), string(source), unsetValue
		}
		return shown, string(source), shown
	}
	if value == 0 {
		return strconv.FormatInt(int64(builtin), 10), sourceBuiltInContainer, unsetValue
	}
	shown := strconv.FormatInt(int64(value), 10)
	return shown, policyBlockSource(origin), shown
}

func formatContainerMin(label string, value *resource.Quantity, source attunev1alpha1.ContainerPolicySource, origin containerFieldOrigin) (effective, src, configured string) {
	floor := attunev1alpha1.DefaultCPUBoundsMin.String()
	if label == "Memory" {
		floor = attunev1alpha1.DefaultMemoryBoundsMin.String()
	}
	if source == attunev1alpha1.ContainerPolicySourceContainer || source == attunev1alpha1.ContainerPolicySourceWildcard {
		if value == nil {
			return floor, string(source), unsetValue
		}
		shown := value.String()
		return shown, string(source), shown
	}
	if value == nil {
		return floor, sourceBuiltInContainer, unsetValue
	}
	shown := value.String()
	return shown, policyBlockSource(origin), shown
}

func formatContainerMax(value *resource.Quantity, source attunev1alpha1.ContainerPolicySource, origin containerFieldOrigin) (effective, src, configured string) {
	if source == attunev1alpha1.ContainerPolicySourceContainer || source == attunev1alpha1.ContainerPolicySourceWildcard {
		if value == nil {
			return "none", string(source), unsetValue
		}
		shown := value.String()
		return shown, string(source), shown
	}
	if value == nil {
		return "none", sourceBuiltInContainer, unsetValue
	}
	shown := value.String()
	return shown, policyBlockSource(origin), shown
}

func formatContainerControlledValues(value *string, source attunev1alpha1.ContainerPolicySource, origin containerFieldOrigin) (effective, src, configured string) {
	shown := attunev1alpha1.DefaultControlledValues
	if value != nil && *value != "" {
		shown = *value
	}
	if source == attunev1alpha1.ContainerPolicySourceContainer || source == attunev1alpha1.ContainerPolicySourceWildcard {
		if value == nil || *value == "" {
			return shown, string(source), unsetValue
		}
		return shown, string(source), shown
	}
	// ApplyBuiltInDefaults writes RequestsOnly when the field was omitted,
	// so a filled value on the merged policy is not a policy setting.
	if !origin.policySet && origin.inherited == "" {
		return shown, sourceBuiltInContainer, unsetValue
	}
	return shown, policyBlockSource(origin), shown
}

func policyBlockSource(origin containerFieldOrigin) string {
	if origin.policySet {
		return sourcePolicy
	}
	if origin.inherited != "" {
		return origin.inherited
	}
	return sourcePolicy
}

func formatInt32Val(value int32) string {
	if value == 0 {
		return ""
	}
	return strconv.FormatInt(int64(value), 10)
}

func formatStringPtr(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func formatQuantityPtr(value *resource.Quantity) string {
	if value == nil {
		return ""
	}
	return value.String()
}

func formatPercentInt64Ptr(value *int64) string {
	if value == nil {
		return ""
	}
	return fmt.Sprintf("%d%%", *value)
}

func applyBuiltInDefaults(policy *attunev1alpha1.AttunePolicy) {
	pkgdefaults.ApplyBuiltInDefaults(policy)
}

func mergeDefaultsIntoPolicy(policy *attunev1alpha1.AttunePolicy, defaults *attunev1alpha1.AttuneDefaults) {
	pkgdefaults.MergeDefaults(policy, defaults)
}

func printResourceExplanation(resourceName string, current, recommended, explanation map[string]interface{}) {
	key := "cpu"
	currentField := "cpuRequest"
	recommendedField := "cpuRequest"
	if resourceName == "Memory" {
		key = "memory"
		currentField = "memoryRequest"
		recommendedField = "memoryRequest"
	}
	resourceExplanation, _ := explanation[key].(map[string]interface{})
	if len(resourceExplanation) == 0 {
		return
	}
	currentValue, _ := current[currentField].(string)
	finalValue, _ := recommended[recommendedField].(string)

	fmt.Printf("    %s:\n", resourceName)
	fmt.Printf("      Raw percentile:              %s\n", nestedString(resourceExplanation, "rawPercentile"))
	fmt.Printf("      + Overhead (%s%%):           %s\n",
		formatFloat(nestedFloat(resourceExplanation, "overhead")),
		nestedString(resourceExplanation, "afterOverhead"))
	if bf := nestedFloat(resourceExplanation, "burstFactor"); bf > 1.0 {
		fmt.Printf("      x Burst factor (%s):        %s\n",
			formatFloat(bf),
			nestedString(resourceExplanation, "afterBurst"))
	}
	fmt.Printf("      x Confidence factor (%s, confidence %.2f): %s\n",
		formatFloat(nestedFloat(resourceExplanation, "confidenceFactor")),
		nestedFloat(resourceExplanation, "confidence"),
		nestedString(resourceExplanation, "afterConfidence"))
	maxBound := nestedStringMap(resourceExplanation, "bounds", "max")
	if maxBound == "" {
		maxBound = "none"
	}
	fmt.Printf("      Bounds [%s, %s]:         %s%s\n",
		nestedStringMap(resourceExplanation, "bounds", "min"),
		maxBound,
		nestedString(resourceExplanation, "afterBounds"),
		formatAppliedSuffix(nestedString(resourceExplanation, "boundsApplied")))
	fmt.Printf("      Change filter [%s%%, %s%%]: %s%s\n",
		formatFloat(nestedFloat(resourceExplanation, "minChangePercent")),
		formatFloat(nestedFloat(resourceExplanation, "maxChangePercent")),
		nestedString(resourceExplanation, "afterChangeFilter"),
		formatAppliedSuffix(nestedString(resourceExplanation, "changeFilterApplied")))
	fmt.Printf("      Final recommendation:       %s (vs current %s%s)\n",
		finalValue, currentValue, formatDeltaSuffix(currentValue, finalValue))
	if adjustment := nestedString(resourceExplanation, "finalAdjustment"); adjustment != "" {
		fmt.Printf("      Final adjustment:           %s\n", adjustment)
	}
}

// getConditionMessage returns the message for the named condition, or "".
func getConditionMessage(obj unstructured.Unstructured, conditionType string) string {
	conditions, found, err := unstructured.NestedSlice(obj.Object, "status", "conditions")
	if err != nil || !found {
		return ""
	}
	for _, c := range conditions {
		cond, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		if t, _ := cond["type"].(string); t == conditionType {
			msg, _ := cond["message"].(string)
			return msg
		}
	}
	return ""
}

// parseDollarCents parses a dollar string like "$12.78" into cents (1278).
// Returns 0 for empty, dash, or unparseable values.
func parseDollarCents(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" || s == "-" {
		return 0
	}
	s = strings.TrimPrefix(s, "$")
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	return int64(f * 100)
}

// recommendationGrade is wasteGrade unless the workload rec is stale.
// The operator does not resize from stale recs; GRADE must not look live.
func recommendationGrade(rec map[string]interface{}, curCPU, recCPU, curMem, recMem string) string {
	if recStale(rec) {
		return "-"
	}
	return wasteGrade(curCPU, recCPU, curMem, recMem)
}

func recStale(rec map[string]interface{}) bool {
	v, ok := rec["stale"]
	if !ok {
		return false
	}
	b, ok := v.(bool)
	return ok && b
}

func recConfidenceOrStatus(rec map[string]interface{}, confidence float64) string {
	if recStale(rec) {
		return "stale"
	}
	return fmt.Sprintf("%.1f%%", confidence*100)
}

// wasteGrade maps request waste to A-F, or U when under-provisioned.
// Waste is (current-rec)/rec for each resource. More than 10% under
// the recommendation is U and wins over A-F (risk over cost). The
// worse of CPU or memory waste otherwise selects the letter. "-" is
// used when no pair can be compared (collecting, missing rec,
// unparseable, or non-positive rec).
func wasteGrade(curCPU, recCPU, curMem, recMem string) string {
	cpuWaste, cpuOK := requestWaste(curCPU, recCPU)
	memWaste, memOK := requestWaste(curMem, recMem)
	if !cpuOK && !memOK {
		return "-"
	}
	if (cpuOK && cpuWaste < -0.10) || (memOK && memWaste < -0.10) {
		return "U"
	}
	waste := 0.0
	if cpuOK && cpuWaste > waste {
		waste = cpuWaste
	}
	if memOK && memWaste > waste {
		waste = memWaste
	}
	switch {
	case waste < 0.10:
		return "A"
	case waste < 0.25:
		return "B"
	case waste < 0.50:
		return "C"
	case waste < 0.75:
		return "D"
	default:
		return "F"
	}
}

func requestWaste(current, recommended string) (float64, bool) {
	if current == "" || recommended == "" {
		return 0, false
	}
	cur, err := resource.ParseQuantity(current)
	if err != nil {
		return 0, false
	}
	rec, err := resource.ParseQuantity(recommended)
	if err != nil {
		return 0, false
	}
	recMilli := rec.MilliValue()
	if recMilli <= 0 {
		return 0, false
	}
	curMilli := cur.MilliValue()
	return float64(curMilli-recMilli) / float64(recMilli), true
}

// savingsPercent computes the CPU savings percentage from reduction and total strings.
func savingsPercent(saved, total string) string {
	if saved == "-" || saved == "" || total == "" {
		return "-"
	}
	s, err := resource.ParseQuantity(saved)
	if err != nil {
		return "-"
	}
	t, err := resource.ParseQuantity(total)
	if err != nil || t.MilliValue() == 0 {
		return "-"
	}
	pct := float64(s.MilliValue()) * 100.0 / float64(t.MilliValue())
	return fmt.Sprintf("%.0f%%", pct)
}

const conflictCheckFailedHelp = "See docs/guides/troubleshooting.md#conflictcheckfailed"

// readyConditionFields returns the Ready condition status, reason, and message.
func readyConditionFields(item unstructured.Unstructured) (status, reason, message string) {
	conditions, _, _ := unstructured.NestedSlice(item.Object, "status", "conditions")
	for _, c := range conditions {
		cond, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		if t, _ := cond["type"].(string); t == "Ready" {
			status, _ = cond["status"].(string)
			reason, _ = cond["reason"].(string)
			message, _ = cond["message"].(string)
			return status, reason, message
		}
	}
	return "", "", ""
}

// policyShowsReadyFailure is true when last-known recommendations must not be
// presented as healthy: ConflictCheckFailed, or Ready=False with workloadErrors.
func policyShowsReadyFailure(item unstructured.Unstructured) bool {
	status, reason, _ := readyConditionFields(item)
	if reason == attunev1alpha1.ReasonConflictCheckFailed {
		return true
	}
	if status != "False" {
		return false
	}
	errors, found, _ := unstructured.NestedSlice(item.Object, "status", "workloadErrors")
	return found && len(errors) > 0
}

func printReadyFailureWarnings(items []unstructured.Unstructured) {
	sawConflict := false
	for _, item := range items {
		if !policyShowsReadyFailure(item) {
			continue
		}
		_, reason, msg := readyConditionFields(item)
		if reason == "" {
			reason = "Unknown"
		}
		if msg == "" {
			msg = policyReadyReason(item)
		}
		fmt.Fprintf(os.Stderr, "\nWarning: %s/%s Ready=False (%s): %s\n",
			item.GetNamespace(), item.GetName(), reason, msg)
		errors, found, _ := unstructured.NestedSlice(item.Object, "status", "workloadErrors")
		if found {
			for _, e := range errors {
				entry, ok := e.(map[string]interface{})
				if !ok {
					continue
				}
				wl, _ := entry["workload"].(string)
				errMsg, _ := entry["error"].(string)
				if wl == "" && errMsg == "" {
					continue
				}
				fmt.Fprintf(os.Stderr, "  %s: %s\n", wl, errMsg)
			}
		}
		if reason == attunev1alpha1.ReasonConflictCheckFailed {
			sawConflict = true
		}
	}
	if sawConflict {
		fmt.Fprintln(os.Stderr, conflictCheckFailedHelp)
	}
}

// policyReadyReason extracts the Ready condition reason from an unstructured policy.
func policyReadyReason(item unstructured.Unstructured) string {
	status, reason, msg := readyConditionFields(item)
	if status == "False" && msg != "" {
		return msg
	}
	if reason != "" {
		return reason
	}
	if status != "" {
		return status
	}
	return "Pending"
}

func formatMemory(s string) string {
	if s == "" || s == "-" {
		return s
	}
	bytes, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return s
	}
	switch {
	case bytes >= 1<<30:
		return fmt.Sprintf("%.1fGi", float64(bytes)/float64(1<<30))
	case bytes >= 1<<20:
		return fmt.Sprintf("%.0fMi", float64(bytes)/float64(1<<20))
	case bytes >= 1<<10:
		return fmt.Sprintf("%.0fKi", float64(bytes)/float64(1<<10))
	default:
		return fmt.Sprintf("%dB", bytes)
	}
}

func nestedString(obj map[string]interface{}, field string) string {
	value, _ := obj[field].(string)
	return value
}

func nestedFloat(obj map[string]interface{}, field string) float64 {
	value, _ := obj[field].(float64)
	return value
}

func nestedStringMap(obj map[string]interface{}, field, nested string) string {
	child, _ := obj[field].(map[string]interface{})
	if child == nil {
		return ""
	}
	value, _ := child[nested].(string)
	return value
}

func formatFloat(v float64) string {
	return fmt.Sprintf("%.2f", v)
}

func formatAppliedSuffix(value string) string {
	if value == "" {
		return ""
	}
	return fmt.Sprintf(" (%s)", value)
}

func formatDeltaSuffix(currentValue, finalValue string) string {
	currentQty, err := resource.ParseQuantity(currentValue)
	if err != nil {
		return ""
	}
	finalQty, err := resource.ParseQuantity(finalValue)
	if err != nil {
		return ""
	}
	currentMilli := currentQty.MilliValue()
	if currentMilli == 0 {
		return ""
	}
	deltaPct := (float64(finalQty.MilliValue()) - float64(currentMilli)) * 100 / float64(currentMilli)
	return fmt.Sprintf(", %+0.0f%%", deltaPct)
}

func printStructured(ctx context.Context, dynClient dynamic.Interface, namespace, format string) {
	list := fetchPolicies(ctx, dynClient, namespace)

	switch format {
	case "json":
		data, err := json.MarshalIndent(list, "", "  ")
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error marshaling JSON: %v\n", err)
			os.Exit(1)
		}
		fmt.Println(string(data))
	case "yaml":
		data, err := json.Marshal(list)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error marshaling: %v\n", err)
			os.Exit(1)
		}
		yamlData, err := sigsyaml.JSONToYAML(data)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error converting to YAML: %v\n", err)
			os.Exit(1)
		}
		fmt.Print(string(yamlData))
	}
}

// filterPolicies returns items matching the given filter keyword based on the
// Ready condition reason and message. Supported filters: degraded, pending,
// collecting, ready, noworkloads, conflictcheckfailed, invalidconfig,
// workloadcrdmissing. Empty filter returns all items. The default branch
// matches any other reason or message substring, so workloadcrdmissing
// needs no special case. "ready" matches Monitoring and does not match
// WorkloadCRDMissing.
func filterPolicies(items []unstructured.Unstructured, filterFlag string) []unstructured.Unstructured {
	if filterFlag == "" {
		return items
	}
	f := strings.ToLower(filterFlag)
	var result []unstructured.Unstructured
	for _, item := range items {
		_, condReason, condMsg := readyConditionFields(item)
		reason := strings.ToLower(condReason)
		msg := strings.ToLower(condMsg)
		display := strings.ToLower(policyReadyReason(item))
		degraded := strings.ToLower(getConditionReason(item, "Degraded"))
		var match bool
		switch f {
		case "degraded":
			match = degraded != "-" && degraded != ""
		case "pending":
			match = reason == "pending" || display == "pending"
		case "collecting":
			// Use the condition reason only. Ready=False messages such as
			// ConflictCheckFailed must not match as collecting data.
			match = strings.Contains(reason, "insufficientdata") || strings.Contains(reason, "collecting")
		case "ready":
			match = strings.Contains(reason, "monitoring") || strings.Contains(reason, "ready")
		case "noworkloads":
			match = strings.Contains(reason, "noworkloadsfound") || strings.Contains(msg, "no matching workloads")
		default:
			match = strings.Contains(reason, f) || strings.Contains(msg, f)
		}
		if match {
			result = append(result, item)
		}
	}
	return result
}

// sortPolicies sorts items in place by the given key. Supported: name,
// namespace, savings, age. Empty values are a no-op (API order).
func sortPolicies(items []unstructured.Unstructured, sortByFlag string) {
	switch strings.ToLower(sortByFlag) {
	case "name":
		sort.Slice(items, func(i, j int) bool {
			return items[i].GetName() < items[j].GetName()
		})
	case "namespace":
		sort.Slice(items, func(i, j int) bool {
			if items[i].GetNamespace() == items[j].GetNamespace() {
				return items[i].GetName() < items[j].GetName()
			}
			return items[i].GetNamespace() < items[j].GetNamespace()
		})
	case "savings":
		sort.Slice(items, func(i, j int) bool {
			return parseDollarCents(getNestedString(items[i], "status", "savings", "estimatedMonthlySavings")) >
				parseDollarCents(getNestedString(items[j], "status", "savings", "estimatedMonthlySavings"))
		})
	case "age":
		sort.Slice(items, func(i, j int) bool {
			return items[i].GetCreationTimestamp().Time.Before(items[j].GetCreationTimestamp().Time)
		})
	}
}

// formatCanaryStatus returns a summary of the canary rollout state, or "-" if
// the policy is not in Canary mode or has no canary status.
func formatCanaryStatus(item unstructured.Unstructured) string {
	mode := getNestedString(item, "spec", "updateStrategy", "type")
	if mode != "Canary" {
		return "-"
	}
	phase := getNestedString(item, "status", "canary", "phase")
	if phase == "" {
		return "Pending"
	}
	workloads, found, _ := unstructured.NestedSlice(item.Object, "status", "canary", "workloads")
	if found && len(workloads) > 0 {
		promoted := 0
		for _, raw := range workloads {
			m, ok := raw.(map[string]interface{})
			if !ok {
				continue
			}
			if p, _ := m["phase"].(string); p == "FullRollout" {
				promoted++
			}
		}
		return fmt.Sprintf("%s (%d/%d apps)", phase, promoted, len(workloads))
	}
	pods, _, _ := unstructured.NestedStringSlice(item.Object, "status", "canary", "pods")
	if len(pods) > 0 {
		return fmt.Sprintf("%s (%d pods)", phase, len(pods))
	}
	return phase
}

// formatExportMode returns "CM" when recommendation ConfigMaps are on
// after AttuneDefaults merge, or "-" otherwise. An omitted configMap
// inherits. Explicit false stays off.
func formatExportMode(item unstructured.Unstructured, defaults *attunev1alpha1.AttuneDefaults) string {
	if effectiveConfigMapEnabled(item, defaults) {
		return "CM"
	}
	return "-"
}

// effectiveConfigMapEnabled reports the merged export.configMap value.
// A conversion failure falls back to the raw spec bool.
func effectiveConfigMapEnabled(item unstructured.Unstructured, defaults *attunev1alpha1.AttuneDefaults) bool {
	policy := &attunev1alpha1.AttunePolicy{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(item.Object, policy); err != nil {
		return getNestedBool(item, "spec", "updateStrategy", "export", "configMap")
	}
	mergeDefaultsIntoPolicy(policy, defaults)
	if policy.Spec.UpdateStrategy == nil {
		return false
	}
	return policy.Spec.UpdateStrategy.Export.ConfigMapEnabled()
}

// defaultsLookupKey separates AttuneDefaults by cluster context and
// namespace. A single-cluster item has an empty cluster name.
func defaultsLookupKey(cluster, namespace string) string {
	return cluster + "/" + namespace
}

func defaultsForItem(defaultsByKey map[string]*attunev1alpha1.AttuneDefaults, item unstructured.Unstructured) *attunev1alpha1.AttuneDefaults {
	if len(defaultsByKey) == 0 {
		return nil
	}
	return defaultsByKey[defaultsLookupKey(itemCluster(item), item.GetNamespace())]
}

// defaultsForPolicies loads effective AttuneDefaults per policy namespace
// on one cluster. A list error leaves that namespace unset. The caller
// then uses the policy spec alone.
func defaultsForPolicies(ctx context.Context, dynClient dynamic.Interface, items []unstructured.Unstructured) map[string]*attunev1alpha1.AttuneDefaults {
	if len(items) == 0 || dynClient == nil {
		return nil
	}
	out := make(map[string]*attunev1alpha1.AttuneDefaults)
	seen := map[string]struct{}{}
	for _, item := range items {
		key := defaultsLookupKey(itemCluster(item), item.GetNamespace())
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		selected, err := fetchSelectedDefaults(ctx, dynClient, item.GetNamespace())
		if err != nil || selected.defaults == nil {
			continue
		}
		out[key] = selected.defaults
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func formatAge(created time.Time) string {
	dur := time.Since(created)
	switch {
	case dur < time.Minute:
		return fmt.Sprintf("%ds", int(dur.Seconds()))
	case dur < time.Hour:
		return fmt.Sprintf("%dm", int(dur.Minutes()))
	case dur < 24*time.Hour:
		return fmt.Sprintf("%dh", int(dur.Hours()))
	default:
		return fmt.Sprintf("%dd", int(dur.Hours()/24))
	}
}

func printHistory(ctx context.Context, dynClient dynamic.Interface, namespace string) {
	list := fetchPolicies(ctx, dynClient, namespace)
	printHistoryItems(list.Items)
}

func printHistoryItems(items []unstructured.Unstructured) {
	if len(items) == 0 {
		fmt.Println("No AttunePolicies found.")
		return
	}

	showCluster := hasClusterAnnotation(items)
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 3, ' ', 0)
	if showCluster {
		fmt.Fprintln(w, "CLUSTER\tNAMESPACE\tPOLICY\tTIMESTAMP\tWORKLOAD\tCONTAINER\tRESOURCE\tFROM\tTO\tMETHOD\tRESULT\tREASON")
	} else {
		fmt.Fprintln(w, "NAMESPACE\tPOLICY\tTIMESTAMP\tWORKLOAD\tCONTAINER\tRESOURCE\tFROM\tTO\tMETHOD\tRESULT\tREASON")
	}

	var hasEntries bool
	for _, item := range items {
		ns := item.GetNamespace()
		policyName := item.GetName()
		cluster := itemCluster(item)
		history, found, _ := unstructured.NestedSlice(item.Object, "status", "resizeHistory")
		if !found {
			continue
		}

		for _, h := range history {
			entry, ok := h.(map[string]interface{})
			if !ok {
				continue
			}
			ts, _ := entry["timestamp"].(string)
			workload, _ := entry["workload"].(string)
			container, _ := entry["container"].(string)
			histResource, _ := entry["resource"].(string)
			from, _ := entry["from"].(string)
			to, _ := entry["to"].(string)
			method, _ := entry["method"].(string)
			result, _ := entry["result"].(string)
			if method == "" {
				if result == "Evicted" {
					method = "Eviction"
				} else {
					method = "InPlace"
				}
			}

			if t, parseErr := time.Parse(time.RFC3339, ts); parseErr == nil {
				ts = t.Local().Format("Jan 02 15:04")
			}

			reason, _ := entry["reason"].(string)
			if reason == "" {
				reason = "-"
			}

			hasEntries = true
			if showCluster {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
					cluster, ns, policyName, ts, workload, container, histResource, from, to, method, result, reason)
			} else {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
					ns, policyName, ts, workload, container, histResource, from, to, method, result, reason)
			}
		}
	}

	if err := w.Flush(); err != nil {
		fmt.Fprintf(os.Stderr, "Error flushing output: %v\n", err)
	}
	if !hasEntries {
		fmt.Fprintf(os.Stderr, "\nNo resize history found. In-place resizes and eviction fallbacks are recorded in Canary, OneShot, and Auto modes.\n")
	}
}

// printPreview shows per-workload, per-container resource changes that would
// occur if the policy's mode were promoted to Auto (or Canary).
func printPreview(ctx context.Context, dynClient dynamic.Interface, namespace, policyName string) {
	if namespace == "" {
		fmt.Fprintln(os.Stderr, "Error: preview requires a single namespace. Use -n or --namespace.")
		os.Exit(1)
	}

	item, err := dynClient.Resource(gvr).Namespace(namespace).Get(ctx, policyName, metav1.GetOptions{})
	if err != nil {
		exitPolicyGet(namespace, policyName, err)
	}

	mode := getNestedString(*item, "spec", "updateStrategy", "type")
	recs, found, _ := unstructured.NestedSlice(item.Object, "status", "recommendations")
	if !found || len(recs) == 0 {
		fmt.Printf("%s/%s has no recommendations yet (%s). Nothing to preview.\n",
			namespace, policyName, policyReadyReason(*item))
		return
	}

	fmt.Printf("Preview: %s/%s (current mode: %s)\n\n", namespace, policyName, mode)

	w := tabwriter.NewWriter(os.Stdout, 0, 4, 3, ' ', 0)
	fmt.Fprintln(w, "WORKLOAD\tCONTAINER\tRESOURCE\tCURRENT\tRECOMMENDED\tCHANGE")

	for _, r := range recs {
		rec, ok := r.(map[string]interface{})
		if !ok {
			continue
		}
		workload, _ := rec["workload"].(string)
		if recStale(rec) {
			fmt.Fprintf(os.Stderr, "Skipping stale recommendation for %s (no fresh Prometheus data).\n", workload)
			continue
		}
		containers, _ := rec["containers"].([]interface{})

		for _, c := range containers {
			cont, ok := c.(map[string]interface{})
			if !ok {
				continue
			}
			name, _ := cont["name"].(string)
			current, _ := cont["current"].(map[string]interface{})
			recommended, _ := cont["recommended"].(map[string]interface{})

			curCPU, _ := current["cpuRequest"].(string)
			recCPU, _ := recommended["cpuRequest"].(string)
			curMem, _ := current["memoryRequest"].(string)
			recMem, _ := recommended["memoryRequest"].(string)

			cpuDelta := formatDeltaSuffix(curCPU, recCPU)
			memDelta := formatDeltaSuffix(curMem, recMem)

			fmt.Fprintf(w, "%s\t%s\tCPU\t%s\t%s\t%s\n",
				workload, name, curCPU, recCPU, strings.TrimPrefix(cpuDelta, ", "))
			fmt.Fprintf(w, "%s\t%s\tMemory\t%s\t%s\t%s\n",
				workload, name, curMem, recMem, strings.TrimPrefix(memDelta, ", "))
		}
	}

	if err := w.Flush(); err != nil {
		fmt.Fprintf(os.Stderr, "Error flushing output: %v\n", err)
	}

	// Show canary pod count if policy is in Canary mode.
	if canaryPct := configuredCanaryPercentage(*item); canaryPct != "" {
		fmt.Fprintf(os.Stderr, "\nCanary percentage: %s%% of eligible pods will be resized first.\n", canaryPct)
	}

	// Warn about workload errors.
	errors, found, _ := unstructured.NestedSlice(item.Object, "status", "workloadErrors")
	if found && len(errors) > 0 {
		fmt.Fprintf(os.Stderr, "\nWarning: %d workload(s) had errors during last reconcile. Run 'kubectl attune status' for details.\n", len(errors))
	}
}
