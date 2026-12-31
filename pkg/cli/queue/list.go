/*
Copyright 2019 The Volcano Authors.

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

package queue

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/apis/pkg/client/clientset/versioned"
	"volcano.sh/volcano/pkg/cli/podgroup"
	"volcano.sh/volcano/pkg/cli/util"
)

type listFlags struct {
	util.CommonFlags
}

const (
	// Weight of the queue
	Weight string = "Weight"

	// Name of queue
	Name string = "Name"

	// Pending status of the queue
	Pending string = "Pending"

	// Running status of the queue
	Running string = "Running"

	// Unknown status of the queue
	Unknown string = "Unknown"

	// Inqueue status of queue
	Inqueue string = "Inqueue"

	// Completed status of the queue
	Completed string = "Completed"

	// State is state of queue
	State string = "State"

	// Parent of the queue
	Parent string = "Parent"
)

var listQueueFlags = &listFlags{}

// InitListFlags inits all flags.
func InitListFlags(cmd *cobra.Command) {
	util.InitFlags(cmd, &listQueueFlags.CommonFlags)
}

// ListQueue lists all the queue.
func ListQueue(ctx context.Context) error {
	config, err := util.BuildConfig(listQueueFlags.Master, listQueueFlags.Kubeconfig)
	if err != nil {
		return err
	}

	jobClient := versioned.NewForConfigOrDie(config)
	queues, err := jobClient.SchedulingV1beta1().Queues().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}

	if len(queues.Items) == 0 {
		fmt.Printf("No resources found\n")
		return nil
	}

	// Although the featuregate called CustomResourceFieldSelectors is enabled by default after v1.31, there are still
	// users using k8s versions lower than v1.31. Therefore we can only get all the podgroups from kube-apiserver
	// and then filtering them.
	pgList, err := jobClient.SchedulingV1beta1().PodGroups("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("failed to list podgroups with err: %v", err)
	}

	queueStats := make(map[string]*podgroup.PodGroupStatistics, len(queues.Items))
	for _, queue := range queues.Items {
		queueStats[queue.Name] = &podgroup.PodGroupStatistics{}
	}

	for _, pg := range pgList.Items {
		_, ok := queueStats[pg.Spec.Queue]
		if !ok {
			continue
		}
		queueStats[pg.Spec.Queue].StatPodGroupCountsForQueue(&pg)
	}

	PrintQueues(queues, queueStats, os.Stdout)

	return nil
}

// PrintQueues prints queue information.
func PrintQueues(queues *v1beta1.QueueList, queueStats map[string]*podgroup.PodGroupStatistics, writer io.Writer) {
	nameWidth, parentWidth := columnWidths(queues.Items...)
	_, err := fmt.Fprintf(writer, "%-*s%-8s%-8s%-*s%-8s%-8s%-8s%-8s%-8s\n",
		nameWidth, Name, Weight, State, parentWidth, Parent, Inqueue, Pending, Running, Unknown, Completed)
	if err != nil {
		fmt.Printf("Failed to print queue command result: %s.\n", err)
	}

	for _, queue := range queues.Items {
		_, err = fmt.Fprintf(writer, "%-*s%-8d%-8s%-*s%-8d%-8d%-8d%-8d%-8d\n",
			nameWidth, queue.Name, queue.Spec.Weight, queue.Status.State, parentWidth, queue.Spec.Parent,
			queueStats[queue.Name].Inqueue, queueStats[queue.Name].Pending,
			queueStats[queue.Name].Running, queueStats[queue.Name].Unknown,
			queueStats[queue.Name].Completed)
		if err != nil {
			fmt.Printf("Failed to print queue command result: %s.\n", err)
		}
	}
}

// columnWidths widens the Name and Parent columns past their defaults when a
// queue's name or parent would otherwise run into the next column.
func columnWidths(queues ...v1beta1.Queue) (nameWidth, parentWidth int) {
	nameWidth, parentWidth = 25, 8
	for _, queue := range queues {
		nameWidth = max(nameWidth, len(queue.Name)+1)
		parentWidth = max(parentWidth, len(queue.Spec.Parent)+1)
	}
	return nameWidth, parentWidth
}
