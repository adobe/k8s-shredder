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

package handler

import (
	"context"
	"fmt"
	"testing"

	"github.com/adobe/k8s-shredder/pkg/config"
	"github.com/adobe/k8s-shredder/pkg/metrics"
	"github.com/adobe/k8s-shredder/pkg/utils"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func testConfig() config.Config {
	return config.Config{
		UpgradeStatusLabel: "test-upgrade-status",
		ExpiresOnLabel:     "test-expires-on",
		ParkedByLabel:      "test-parked-by",
		ParkedByValue:      "k8s-shredder",
		ParkingReasonLabel: "test-reason",
		ParkedNodeTaint:    "test-upgrade-status=parked:NoSchedule",
	}
}

func parkedNode(name string, cordoned bool, taints ...v1.Taint) *v1.Node {
	return &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{
			"test-upgrade-status": "parked",
			"test-expires-on":     "9999999999",
		}},
		Spec: v1.NodeSpec{Unschedulable: cordoned, Taints: taints},
	}
}

func newTestHandler(client *fake.Clientset) *Handler {
	return NewHandler(&utils.AppContext{Context: context.Background(), K8sClient: client, Config: testConfig()})
}

func counter(reason string) float64 {
	return counterValue(metrics.ShredderNodesUnparkedTotal.WithLabelValues(reason))
}

var parkingTaint = v1.Taint{Key: "test-upgrade-status", Value: "parked", Effect: v1.TaintEffectNoSchedule}

func TestUnparkIfParkingBroken(t *testing.T) {
	tests := []struct {
		name       string
		node       *v1.Node
		wantUnpark bool
		reason     string
	}{
		{"intact node is left alone", parkedNode("n", true, parkingTaint), false, ""},
		{"uncordoned node is unparked", parkedNode("n", false, parkingTaint), true, utils.IntegrityNotCordoned},
		{"node without taint is unparked", parkedNode("n", true), true, utils.IntegrityTaintMissing},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewClientset(tt.node)
			h := newTestHandler(client)
			before := counter(tt.reason)

			assert.Equal(t, tt.wantUnpark, h.unparkIfParkingBroken(*tt.node))

			got, err := client.CoreV1().Nodes().Get(context.Background(), "n", metav1.GetOptions{})
			require.NoError(t, err)
			if tt.wantUnpark {
				assert.Equal(t, "unparked", got.Labels["test-upgrade-status"])
				assert.NotContains(t, got.Labels, "test-expires-on")
				assert.False(t, got.Spec.Unschedulable)
				assert.False(t, utils.NodeHasTaint(*got, "test-upgrade-status"))
				assert.Equal(t, float64(1), counter(tt.reason)-before)
			} else {
				assert.Equal(t, "parked", got.Labels["test-upgrade-status"])
				assert.True(t, got.Spec.Unschedulable)
			}
		})
	}
}

func TestUnparkIfParkingBroken_UnparkFailureIsCountedAndSkipsNode(t *testing.T) {
	node := parkedNode("n", false, parkingTaint)
	client := fake.NewClientset(node)
	client.PrependReactor("update", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("boom")
	})
	h := newTestHandler(client)
	failedBefore := counterValue(metrics.ShredderNodesUnparkFailedTotal)
	unparkedBefore := counter(utils.IntegrityNotCordoned)

	assert.True(t, h.unparkIfParkingBroken(*node), "node must not be processed this loop")
	assert.Equal(t, float64(1), counterValue(metrics.ShredderNodesUnparkFailedTotal)-failedBefore)
	assert.Equal(t, float64(0), counter(utils.IntegrityNotCordoned)-unparkedBefore)
}

func counterValue(c prometheus.Collector) float64 {
	m := &dto.Metric{}
	if err := c.(prometheus.Metric).Write(m); err != nil {
		panic(err)
	}
	return m.GetCounter().GetValue()
}
