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

// Command kubectl-imgbuild is a lightweight kubectl plugin for inspecting
// three-stage build logs across <ns>-build namespaces, cancelling builds, and
// triggering retries.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/imagebuild"
	"github.com/scclabs/imgbuild/pkg/naming"
)

const cliUsage = `Usage: kubectl imgbuild <logs|cancel|retry> [flags] <imagebuild-name>

  logs    Stream clone, build, push, and index container logs from <namespace>-build
  cancel  Gracefully cancel a pending or running ImageBuild via annotation
  retry   Clone an existing ImageBuild spec into a new ImageBuild run
`

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	if err := runCLI(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func runCLI(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		_, _ = fmt.Fprint(out, cliUsage)
		return nil
	}
	sub, rest := args[0], args[1:]
	fs := flag.NewFlagSet("kubectl-imgbuild "+sub, flag.ContinueOnError)
	var namespace, kubeconfig, kubeContext string
	var follow bool
	fs.StringVar(&namespace, "n", "", "Kubernetes namespace (defaults to current kubeconfig context)")
	fs.StringVar(&namespace, "namespace", "", "Kubernetes namespace (defaults to current kubeconfig context)")
	fs.StringVar(&kubeconfig, "kubeconfig", "", "Path to kubeconfig file")
	fs.StringVar(&kubeContext, "context", "", "Kubeconfig context name")
	if sub == "logs" {
		fs.BoolVar(&follow, "f", false, "Follow log output")
		fs.BoolVar(&follow, "follow", false, "Follow log output")
	}
	if err := fs.Parse(rest); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("expected exactly one ImageBuild name")
	}
	name := fs.Arg(0)

	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfig != "" {
		loadingRules.ExplicitPath = kubeconfig
	}
	overrides := &clientcmd.ConfigOverrides{}
	if kubeContext != "" {
		overrides.CurrentContext = kubeContext
	}
	cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, overrides)
	if namespace == "" {
		ns, _, err := cc.Namespace()
		if err != nil || ns == "" {
			ns = "default"
		}
		namespace = ns
	}
	restCfg, err := cc.ClientConfig()
	if err != nil {
		return fmt.Errorf("load kubeconfig: %w", err)
	}
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = v1.AddToScheme(scheme)
	cl, err := client.New(restCfg, client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("create k8s client: %w", err)
	}

	switch sub {
	case "logs":
		cs, err := kubernetes.NewForConfig(restCfg)
		if err != nil {
			return err
		}
		return streamBuildLogs(ctx, cs, namespace, name, follow, out)
	case "cancel":
		return cancelBuildCLI(ctx, cl, namespace, name, out)
	case "retry":
		return retryBuildCLI(ctx, cl, namespace, name, out)
	default:
		return fmt.Errorf("unknown subcommand %q", sub)
	}
}

func streamBuildLogs(
	ctx context.Context,
	cs kubernetes.Interface,
	namespace, name string,
	follow bool,
	out io.Writer,
) error {
	bns := naming.BuildNamespace(namespace)
	pods, err := cs.CoreV1().Pods(bns).List(ctx, metav1.ListOptions{
		LabelSelector: naming.LabelImageBuild + "=" + name,
	})
	if err != nil {
		return fmt.Errorf("list build pods in %s: %w", bns, err)
	}
	if len(pods.Items) == 0 {
		return fmt.Errorf("no build pods found for ImageBuild %s/%s in namespace %s", namespace, name, bns)
	}
	// Sort pods oldest-first so multi-arch platform pods and the index pod stream in order.
	slices.SortFunc(pods.Items, func(a, b corev1.Pod) int {
		if a.CreationTimestamp.Before(&b.CreationTimestamp) {
			return -1
		}
		if b.CreationTimestamp.Before(&a.CreationTimestamp) {
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	containers := []string{
		imagebuild.ContainerClone,
		imagebuild.ContainerBuild,
		imagebuild.ContainerPush,
		imagebuild.ContainerIndex,
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		for _, cName := range containers {
			if !podHasContainer(pod, cName) {
				continue
			}
			_, _ = fmt.Fprintf(out, "=== [%s/%s] container: %s ===\n", bns, pod.Name, cName)
			req := cs.CoreV1().Pods(bns).GetLogs(pod.Name, &corev1.PodLogOptions{
				Container: cName,
				Follow:    follow,
			})
			rc, lerr := req.Stream(ctx)
			if lerr != nil {
				_, _ = fmt.Fprintf(out, "(unavailable: %v)\n", lerr)
				continue
			}
			_, _ = io.Copy(out, rc)
			_ = rc.Close()
		}
	}
	return nil
}

func podHasContainer(pod *corev1.Pod, name string) bool {
	for _, c := range pod.Spec.InitContainers {
		if c.Name == name {
			return true
		}
	}
	for _, c := range pod.Spec.Containers {
		if c.Name == name {
			return true
		}
	}
	return false
}

func cancelBuildCLI(ctx context.Context, cl client.Client, namespace, name string, out io.Writer) error {
	b := &v1.ImageBuild{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, b); err != nil {
		return err
	}
	base := b.DeepCopy()
	if b.Annotations == nil {
		b.Annotations = map[string]string{}
	}
	b.Annotations[naming.AnnotationCancel] = "true"
	if err := cl.Patch(ctx, b, client.MergeFrom(base)); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "Annotated ImageBuild %s/%s for cancellation\n", namespace, name)
	return nil
}

func retryBuildCLI(ctx context.Context, cl client.Client, namespace, name string, out io.Writer) error {
	orig := &v1.ImageBuild{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, orig); err != nil {
		return err
	}
	suffix := fmt.Sprintf("-retry-%d", time.Now().UTC().Unix())
	newName := orig.Name
	if len(newName)+len(suffix) > 63 {
		newName = strings.TrimRight(newName[:63-len(suffix)], "-")
	}
	newName += suffix
	next := &v1.ImageBuild{
		ObjectMeta: metav1.ObjectMeta{
			Name:      newName,
			Namespace: namespace,
		},
		Spec: *orig.Spec.DeepCopy(),
	}
	if err := cl.Create(ctx, next); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "Created retry ImageBuild %s/%s\n", namespace, newName)
	return nil
}
