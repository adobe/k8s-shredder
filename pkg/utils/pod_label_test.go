/*
Copyright 2026 Adobe. All rights reserved.
This file is licensed to you under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License. You may obtain a copy
of the License at http://www.apache.org/licenses/LICENSE-2.0
Unless required by applicable law or agreed to in writing, software distributed under
the License is distributed on an "AS IS" BASIS, WITHOUT WARRANTIES OR REPRESENTATIONS
OF ANY KIND, either express or implied. See the License for the specific language
governing permissions and limitations under the License.
*/

package utils

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/adobe/k8s-shredder/pkg/config"
	"github.com/adobe/k8s-shredder/pkg/metrics"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func testParkingLabels() ParkingLabels {
	return ParkingLabels{
		UpgradeStatusLabel: "test-upgrade-status",
		UpgradeStatusValue: "parked",
		ExpiresOnLabel:     "test-expires-on",
		ExpiresOnValue:     "1234567890",
		ParkedByLabel:      "test-parked-by",
		ParkedByValue:      "k8s-shredder",
		ParkingReasonLabel: "test-reason",
		ParkingReasonValue: "unit-test",
	}
}

func newLabelTestPod() *v1.Pod {
	return &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", Labels: map[string]string{"app": "x"}}}
}

// patchFailures makes the first n pod patch calls return err produced by errFn, then succeed
func patchFailures(client *fake.Clientset, n int, errFn func() error) *int {
	calls := 0
	client.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		calls++
		if calls <= n {
			return true, nil, errFn()
		}
		return false, nil, nil
	})
	return &calls
}

func setFastRetries(t *testing.T) {
	old := podLabelRetryBaseDelay
	podLabelRetryBaseDelay = time.Millisecond
	t.Cleanup(func() { podLabelRetryBaseDelay = old })
}

func TestLabelPod_Success(t *testing.T) {
	pod := newLabelTestPod()
	client := fake.NewClientset(pod)

	err := labelPod(context.Background(), client, *pod, testParkingLabels(), false, log.NewEntry(log.New()))
	require.NoError(t, err)

	got, err := client.CoreV1().Pods("ns").Get(context.Background(), "p", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "parked", got.Labels["test-upgrade-status"])
	assert.Equal(t, "1234567890", got.Labels["test-expires-on"])
	assert.Equal(t, "x", got.Labels["app"], "existing labels must be preserved")
}

func TestLabelPod_RetriesTransientErrorsThenSucceeds(t *testing.T) {
	setFastRetries(t)
	pod := newLabelTestPod()
	client := fake.NewClientset(pod)
	calls := patchFailures(client, 4, func() error {
		return apierrors.NewServiceUnavailable("etcd hiccup")
	})

	retriesBefore := counterValue(metrics.ShredderPodLabelRetriesTotal)
	err := labelPod(context.Background(), client, *pod, testParkingLabels(), false, log.NewEntry(log.New()))
	require.NoError(t, err)

	assert.Equal(t, 5, *calls, "4 failures + 1 success = 5 attempts")
	assert.Equal(t, float64(4), counterValue(metrics.ShredderPodLabelRetriesTotal)-retriesBefore)
}

func TestLabelPod_RetriesConflictAndNetworkErrors(t *testing.T) {
	setFastRetries(t)
	for name, errFn := range map[string]func() error{
		"conflict": func() error {
			return apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, "p", fmt.Errorf("changed"))
		},
		"timeout":  func() error { return apierrors.NewServerTimeout(schema.GroupResource{Resource: "pods"}, "patch", 1) },
		"throttle": func() error { return apierrors.NewTooManyRequests("slow down", 1) },
		"network":  func() error { return fmt.Errorf("connection reset by peer") },
	} {
		t.Run(name, func(t *testing.T) {
			pod := newLabelTestPod()
			client := fake.NewClientset(pod)
			calls := patchFailures(client, 1, errFn)
			require.NoError(t, labelPod(context.Background(), client, *pod, testParkingLabels(), false, log.NewEntry(log.New())))
			assert.Equal(t, 2, *calls)
		})
	}
}

func TestLabelPod_GivesUpAfterFiveAttempts(t *testing.T) {
	setFastRetries(t)
	pod := newLabelTestPod()
	client := fake.NewClientset(pod)
	calls := patchFailures(client, 100, func() error { return apierrors.NewServiceUnavailable("down") })

	exhaustedBefore := counterValue(metrics.ShredderPodLabelFailuresTotal.WithLabelValues(podLabelFailureRetriesExhausted))
	err := labelPod(context.Background(), client, *pod, testParkingLabels(), false, log.NewEntry(log.New()))
	require.Error(t, err)

	assert.Equal(t, 5, *calls)
	assert.Equal(t, float64(1), counterValue(metrics.ShredderPodLabelFailuresTotal.WithLabelValues(podLabelFailureRetriesExhausted))-exhaustedBefore)
}

func TestLabelPod_PermanentErrorsAreNotRetried(t *testing.T) {
	setFastRetries(t)
	gr := schema.GroupResource{Resource: "pods"}
	for name, errFn := range map[string]func() error{
		"admission denied": func() error {
			return apierrors.NewForbidden(gr, "p", fmt.Errorf(`admission webhook "policy.example.com" denied the request`))
		},
		"immutable": func() error {
			return apierrors.NewInvalid(schema.GroupKind{Kind: "Pod"}, "p", nil)
		},
		"bad request": func() error { return apierrors.NewBadRequest("pod updates may not change fields") },
	} {
		t.Run(name, func(t *testing.T) {
			pod := newLabelTestPod()
			client := fake.NewClientset(pod)
			calls := patchFailures(client, 100, errFn)

			before := counterValue(metrics.ShredderPodLabelFailuresTotal.WithLabelValues(podLabelFailurePermanent))
			err := labelPod(context.Background(), client, *pod, testParkingLabels(), false, log.NewEntry(log.New()))
			require.Error(t, err)

			assert.Equal(t, 1, *calls, "permanent errors must not be retried")
			assert.Equal(t, float64(1), counterValue(metrics.ShredderPodLabelFailuresTotal.WithLabelValues(podLabelFailurePermanent))-before)
		})
	}
}

func TestLabelPod_PodGoneIsNotAnError(t *testing.T) {
	pod := newLabelTestPod() // never added to the fake client
	client := fake.NewClientset()

	before := counterValue(metrics.ShredderPodLabelFailuresTotal.WithLabelValues(podLabelFailureNotFound))
	require.NoError(t, labelPod(context.Background(), client, *pod, testParkingLabels(), false, log.NewEntry(log.New())))
	assert.Equal(t, float64(1), counterValue(metrics.ShredderPodLabelFailuresTotal.WithLabelValues(podLabelFailureNotFound))-before)
}

func TestLabelPod_StopsRetryingWhenContextCancelled(t *testing.T) {
	old := podLabelRetryBaseDelay
	podLabelRetryBaseDelay = time.Hour
	t.Cleanup(func() { podLabelRetryBaseDelay = old })

	pod := newLabelTestPod()
	client := fake.NewClientset(pod)
	calls := patchFailures(client, 100, func() error { return apierrors.NewServiceUnavailable("down") })

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := labelPod(ctx, client, *pod, testParkingLabels(), false, log.NewEntry(log.New()))
	require.Error(t, err)
	assert.Equal(t, 1, *calls)
}

func TestLabelPod_DryRunAndAlreadyParkedDoNotPatch(t *testing.T) {
	pod := newLabelTestPod()
	client := fake.NewClientset(pod)
	calls := patchFailures(client, 0, func() error { return nil })

	require.NoError(t, labelPod(context.Background(), client, *pod, testParkingLabels(), true, log.NewEntry(log.New())))

	parked := newLabelTestPod()
	parked.Labels["test-upgrade-status"] = "parked"
	parked.Labels["test-expires-on"] = "1"
	require.NoError(t, labelPod(context.Background(), client, *parked, testParkingLabels(), false, log.NewEntry(log.New())))

	assert.Equal(t, 0, *calls)
}

// A pod that can't be labeled must not prevent the node from staying parked or other pods from being labeled
func TestParkNodes_PodLabelFailureKeepsNodeParked(t *testing.T) {
	setFastRetries(t)
	cfg := config.Config{
		UpgradeStatusLabel: "test-upgrade-status",
		ExpiresOnLabel:     "test-expires-on",
		ParkedByLabel:      "test-parked-by",
		ParkedByValue:      "k8s-shredder",
		ParkingReasonLabel: "test-reason",
		ParkedNodeTaint:    "test-upgrade-status=parked:NoSchedule",
		ParkedNodeTTL:      time.Hour,
	}
	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1", Labels: map[string]string{}}}
	denied := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "denied", Namespace: "ns"}, Spec: v1.PodSpec{NodeName: "n1"}}
	ok := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "ok", Namespace: "ns"}, Spec: v1.PodSpec{NodeName: "n1"}}
	client := fake.NewClientset(node, denied, ok)
	client.PrependReactor("patch", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.(k8stesting.PatchAction).GetName() == "denied" {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "denied", fmt.Errorf("denied by webhook"))
		}
		return false, nil, nil
	})

	require.NoError(t, ParkNodes(context.Background(), client, []NodeInfo{{Name: "n1"}}, cfg, false, "test", log.NewEntry(log.New())))

	gotNode, _ := client.CoreV1().Nodes().Get(context.Background(), "n1", metav1.GetOptions{})
	assert.Equal(t, "parked", gotNode.Labels["test-upgrade-status"])
	assert.True(t, gotNode.Spec.Unschedulable)
	assert.Empty(t, CheckParkedNodeIntegrity(*gotNode, cfg, log.NewEntry(log.New())))

	gotOK, _ := client.CoreV1().Pods("ns").Get(context.Background(), "ok", metav1.GetOptions{})
	assert.Equal(t, "parked", gotOK.Labels["test-upgrade-status"])
	gotDenied, _ := client.CoreV1().Pods("ns").Get(context.Background(), "denied", metav1.GetOptions{})
	assert.Empty(t, gotDenied.Labels["test-upgrade-status"])
}

func TestCheckParkedNodeIntegrity(t *testing.T) {
	cfg := config.Config{ParkedNodeTaint: "shredder/parked=true:NoSchedule"}
	taint := v1.Taint{Key: "shredder/parked", Value: "true", Effect: v1.TaintEffectNoSchedule}
	logger := log.NewEntry(log.New())

	tests := []struct {
		name string
		node v1.Node
		cfg  config.Config
		want string
	}{
		{"intact", v1.Node{Spec: v1.NodeSpec{Unschedulable: true, Taints: []v1.Taint{taint}}}, cfg, ""},
		{"not cordoned", v1.Node{Spec: v1.NodeSpec{Taints: []v1.Taint{taint}}}, cfg, IntegrityNotCordoned},
		{"taint missing", v1.Node{Spec: v1.NodeSpec{Unschedulable: true}}, cfg, IntegrityTaintMissing},
		{"different taint effect", v1.Node{Spec: v1.NodeSpec{Unschedulable: true, Taints: []v1.Taint{{Key: "shredder/parked", Value: "true", Effect: v1.TaintEffectNoExecute}}}}, cfg, IntegrityTaintMissing},
		{"neither cordoned nor tainted", v1.Node{}, cfg, IntegrityNotCordoned},
		{"no taint configured", v1.Node{Spec: v1.NodeSpec{Unschedulable: true}}, config.Config{}, ""},
		{"unparsable taint config is not treated as missing", v1.Node{Spec: v1.NodeSpec{Unschedulable: true}}, config.Config{ParkedNodeTaint: "garbage"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, CheckParkedNodeIntegrity(tt.node, tt.cfg, logger))
		})
	}
}

func counterValue(c prometheus.Collector) float64 {
	m := &dto.Metric{}
	if err := c.(prometheus.Metric).Write(m); err != nil {
		panic(err)
	}
	return m.GetCounter().GetValue()
}
