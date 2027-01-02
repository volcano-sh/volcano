/*
Copyright 2026 The Volcano Authors.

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

package job

import (
	"context"
	"errors"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
)

func TestInitiateJobPluginFailureDoesNotLeakControlledResources(t *testing.T) {
	controller := newFakeController()
	job := &batch.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "svc-retry",
			Namespace:       "default",
			UID:             "svc-retry-uid",
			ResourceVersion: "1",
		},
		Spec: batch.JobSpec{
			Plugins: map[string][]string{"svc": {}},
			Tasks: []batch.TaskSpec{{
				Name:     "worker",
				Replicas: 1,
				Template: v1.PodTemplateSpec{
					Spec: v1.PodSpec{
						Containers: []v1.Container{{Name: "worker"}},
					},
				},
			}},
		},
	}

	if _, err := controller.vcClient.BatchV1alpha1().Jobs(job.Namespace).Create(
		context.Background(), job, metav1.CreateOptions{}); err != nil {
		t.Fatalf("failed to create Job: %v", err)
	}
	if err := controller.cache.Add(job); err != nil {
		t.Fatalf("failed to add Job to cache: %v", err)
	}

	networkPolicyAttempts := 0
	controller.kubeClient.(*kubefake.Clientset).PrependReactor("create", "networkpolicies",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			networkPolicyAttempts++
			if networkPolicyAttempts == 1 {
				return true, nil, errors.New("injected NetworkPolicy create failure")
			}
			return false, nil, nil
		})

	if _, err := controller.initiateJob(job.DeepCopy()); err == nil {
		t.Fatal("initiateJob() succeeded on the first attempt, want injected plugin error")
	}

	cachedJob, err := controller.cache.Get(job.UID)
	if err != nil {
		t.Fatalf("failed to get Job from cache: %v", err)
	}
	if _, found := cachedJob.Job.Status.ControlledResources["plugin-svc"]; found {
		t.Fatal("failed plugin left plugin-svc in the cached ControlledResources")
	}

	if _, err := controller.kubeClient.NetworkingV1().NetworkPolicies(job.Namespace).Get(
		context.Background(), job.Name, metav1.GetOptions{}); err == nil {
		t.Fatal("NetworkPolicy unexpectedly exists after the injected failure")
	}

	retryJob := cachedJob.Job.DeepCopy()
	if err := controller.pluginOnJobAdd(retryJob); err != nil {
		t.Fatalf("pluginOnJobAdd() on retry failed: %v", err)
	}
	if _, err := controller.kubeClient.NetworkingV1().NetworkPolicies(job.Namespace).Get(
		context.Background(), job.Name, metav1.GetOptions{}); err != nil {
		t.Fatalf("NetworkPolicy was not created on retry: %v", err)
	}
}
