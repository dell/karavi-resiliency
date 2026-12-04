// Copyright © 2021-2026 Dell Inc. or its subsidiaries. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package monitor

import (
	"context"
	"fmt"
	"os"
	"testing"

	"podmon/internal/mocks"

	"github.com/dell/csmlog"
	"github.com/cucumber/godog"
	v1 "k8s.io/api/core/v1"
)

func TestMain(m *testing.M) {
	status := 0
	if st := m.Run(); st > status {
		status = st
	}
	fmt.Printf("status %d\n", status)
	os.Exit(status)
}

func TestMonitor(t *testing.T) {
	csmlog.Infof("Starting monitor test")
	godogOptions := godog.Options{
		Format: "pretty,junit:monitor-junit-report.xml",
		Paths:  []string{"features"},
		Tags:   "monitor",
	}
	status := godog.TestSuite{
		Name:                "monitor",
		ScenarioInitializer: MonitorTestScenarioInit,
		Options:             &godogOptions,
	}.Run()
	if status != 0 {
		t.Error("There were failed monitor tests")
	}
	csmlog.Infof("Monitor test finished")
}

func TestControllerMode(t *testing.T) {
	csmlog.Infof("Starting controller-mode test")
	godogOptions := godog.Options{
		Format: "pretty,junit:controller-mode-junit-report.xml",
		Paths:  []string{"features"},
		Tags:   "controller-mode",
	}
	status := godog.TestSuite{
		Name:                "monitor",
		ScenarioInitializer: MonitorTestScenarioInit,
		Options:             &godogOptions,
	}.Run()
	if status != 0 {
		t.Error("There were failed node-mode tests")
	}
	csmlog.Infof("Controller-mode test finished")
}

func TestNodeMode(t *testing.T) {
	csmlog.Infof("Starting node-mode test")
	godogOptions := godog.Options{
		Format: "pretty,junit:node-mode-junit-report.xml",
		Paths:  []string{"features"},
		Tags:   "node-mode",
	}
	status := godog.TestSuite{
		Name:                "node-mode",
		ScenarioInitializer: MonitorTestScenarioInit,
		Options:             &godogOptions,
	}.Run()
	if status != 0 {
		t.Error("There were failed node-mode tests")
	}
	csmlog.Infof("Node-mode test finished")
}

func TestMapEqualsMap(t *testing.T) {
	cases := []struct {
		mapA, mapB map[string]string
		result     bool
	}{
		{
			map[string]string{"key": "value"},
			map[string]string{"key": "value"},
			true,
		},
		{
			map[string]string{"key": "value"},
			map[string]string{"value": "key"},
			false,
		},
		{
			map[string]string{"key": "value"},
			map[string]string{},
			false,
		},
	}
	for caseNum, acase := range cases {
		result := mapEqualsMap(acase.mapA, acase.mapB)
		if result != acase.result {
			t.Errorf("Case %d: Expected %t got %t", caseNum, acase.result, result)
		}
	}
}

func newConnectivityTestNode(t *testing.T) (*mocks.CSIMock, *mocks.K8sMock, *v1.Node, *PodMonitorType) {
	csiMock := new(mocks.CSIMock)
	CSIApi = csiMock
	k8sMock := new(mocks.K8sMock)
	k8sMock.Initialize()
	K8sAPI = k8sMock
	node, err := k8sMock.GetNode(context.Background(), "node1")
	if err != nil {
		t.Fatal(err)
	}
	cm := &PodMonitorType{DriverPathStr: "csi-vxflexos.dellemc.com", CSIExtensionsPresent: true}
	cm.StoreNodeUID(node.ObjectMeta.Name, string(node.ObjectMeta.UID))
	return csiMock, k8sMock, node, cm
}

func TestCheckConnectivityCountsProbeErrorsAsLoss(t *testing.T) {
	savedCSIApi, savedThreshold := CSIApi, ArrayConnectivityConnectionLossThreshold
	defer func() { CSIApi, ArrayConnectivityConnectionLossThreshold = savedCSIApi, savedThreshold }()
	ArrayConnectivityConnectionLossThreshold = 3
	csiMock, _, node, cm := newConnectivityTestNode(t)
	nacc := &nodeArrayConnectivityCache{}
	sample := func() bool {
		nacc.ResetSampled()
		return nacc.CheckConnectivity(cm, node, defaultArray)
	}

	csiMock.InducedErrors.ValidateVolumeHostConnectivity = true
	for i := 1; i < ArrayConnectivityConnectionLossThreshold; i++ {
		if !sample() {
			t.Fatalf("expected connected after %d probe errors, below the threshold", i)
		}
	}
	if sample() {
		t.Fatal("expected sustained probe errors to be declared a connectivity loss")
	}

	csiMock.InducedErrors.ValidateVolumeHostConnectivity = false
	csiMock.ValidateVolumeHostConnectivityResponse.Connected = true
	if !sample() {
		t.Fatal("expected a connected sample to restore connectivity")
	}

	csiMock.ValidateVolumeHostConnectivityResponse.Connected = false
	for i := 0; i < ArrayConnectivityConnectionLossThreshold; i++ {
		sample()
	}
	csiMock.InducedErrors.ValidateVolumeHostConnectivity = true
	if sample() {
		t.Fatal("expected probe error to retain the connectivity loss state")
	}
}

func TestCheckConnectivityWithoutCSINodeIDAssumesConnected(t *testing.T) {
	savedCSIApi := CSIApi
	defer func() { CSIApi = savedCSIApi }()
	csiMock, _, node, cm := newConnectivityTestNode(t)
	cm.DriverPathStr = "csi-unknown.dellemc.com"
	csiMock.InducedErrors.ValidateVolumeHostConnectivity = true
	nacc := &nodeArrayConnectivityCache{}
	for i := 0; i < 2*ArrayConnectivityConnectionLossThreshold; i++ {
		nacc.ResetSampled()
		if !nacc.CheckConnectivity(cm, node, defaultArray) {
			t.Fatal("expected a node without a CSI node id to be assumed connected")
		}
	}
}

func TestNodeTaintRemovalFailureKeepsRecoveryQuorum(t *testing.T) {
	savedCSIApi, savedK8sAPI, savedThreshold, savedKey := CSIApi, K8sAPI, ArrayConnectivityConnectionLossThreshold, PodmonTaintKey
	defer func() {
		CSIApi, K8sAPI, ArrayConnectivityConnectionLossThreshold, PodmonTaintKey = savedCSIApi, savedK8sAPI, savedThreshold, savedKey
	}()
	ArrayConnectivityConnectionLossThreshold = 3
	PodmonTaintKey = "vxflexos.podmon.storage.dell.com"
	csiMock, k8sMock, node, cm := newConnectivityTestNode(t)
	csiMock.ValidateVolumeHostConnectivityResponse.Connected = true
	if err := taintNode(node.ObjectMeta.Name, PodmonTaintKey, false); err != nil {
		t.Fatal(err)
	}
	cleanup := func() bool {
		n, _ := k8sMock.GetNode(context.Background(), node.ObjectMeta.Name)
		return cm.nodeModeCleanupPods(n)
	}
	tainted := func() bool {
		n, _ := k8sMock.GetNode(context.Background(), node.ObjectMeta.Name)
		return nodeHasTaint(n, PodmonTaintKey, v1.TaintEffectNoSchedule)
	}

	k8sMock.InducedErrors.TaintNode = true
	for i := 0; i < ArrayConnectivityConnectionLossThreshold; i++ {
		if cleanup() {
			t.Fatalf("cleanup %d: expected taint removal failure to return false", i)
		}
	}
	if !tainted() {
		t.Fatal("expected taint to be retained after API failure")
	}
	if cm.arrayRecoveryCount != ArrayConnectivityConnectionLossThreshold {
		t.Fatalf("expected recovery count %d to be preserved, got %d", ArrayConnectivityConnectionLossThreshold, cm.arrayRecoveryCount)
	}

	k8sMock.InducedErrors.TaintNode = false
	if !cleanup() || tainted() {
		t.Fatal("expected taint removed on first retry after API recovers")
	}
	if cm.arrayRecoveryCount != 0 {
		t.Fatalf("expected recovery count reset after successful untaint, got %d", cm.arrayRecoveryCount)
	}
}

func TestCheckConnectivityWithoutCSINodeIDSampledOncePerPoll(t *testing.T) {
	savedCSIApi := CSIApi
	defer func() { CSIApi = savedCSIApi }()
	_, _, node, cm := newConnectivityTestNode(t)
	cm.DriverPathStr = "csi-unknown.dellemc.com"
	nacc := &nodeArrayConnectivityCache{}
	nacc.ResetSampled()
	key := node.ObjectMeta.Name + ":" + defaultArray
	if !nacc.CheckConnectivity(cm, node, defaultArray) || !nacc.nodeArrayConnectivitySampled[key] {
		t.Fatal("expected unmanaged node to be assumed connected and marked sampled")
	}
}

func TestCheckConnectivityUnknownIsNotCountedAsLoss(t *testing.T) {
	savedCSIApi, savedThreshold := CSIApi, ArrayConnectivityConnectionLossThreshold
	defer func() { CSIApi, ArrayConnectivityConnectionLossThreshold = savedCSIApi, savedThreshold }()
	ArrayConnectivityConnectionLossThreshold = 3
	csiMock, _, node, cm := newConnectivityTestNode(t)
	csiMock.ValidateVolumeHostConnectivityResponse.Connected = false
	csiMock.ConnectivityUnknownWithoutVolumeIDs = true
	nacc := &nodeArrayConnectivityCache{}
	for i := 0; i < 2*ArrayConnectivityConnectionLossThreshold; i++ {
		nacc.ResetSampled()
		if !nacc.CheckConnectivity(cm, node, defaultArray) {
			t.Fatalf("poll %d: expected driver-reported unknown connectivity not to be declared a loss", i)
		}
	}
}

func TestCheckConnectivityUnknownDueToErrorStillCountsAsLoss(t *testing.T) {
	savedCSIApi, savedThreshold := CSIApi, ArrayConnectivityConnectionLossThreshold
	defer func() { CSIApi, ArrayConnectivityConnectionLossThreshold = savedCSIApi, savedThreshold }()
	ArrayConnectivityConnectionLossThreshold = 3
	csiMock, _, node, cm := newConnectivityTestNode(t)
	csiMock.ConnectivityUnknownDueToError = true
	nacc := &nodeArrayConnectivityCache{}
	sample := func() bool {
		nacc.ResetSampled()
		return nacc.CheckConnectivity(cm, node, defaultArray)
	}
	for i := 1; i < ArrayConnectivityConnectionLossThreshold; i++ {
		if !sample() {
			t.Fatalf("expected connected after %d failed samples, below the threshold", i)
		}
	}
	if sample() {
		t.Fatal("expected a driver reply 'connectivity unknown ... due to <err>' to count as a failed sample and declare loss")
	}
}

func TestNodeTaintRetainedWhenUnknownDueToErrorAndNoVolumesTracked(t *testing.T) {
	savedCSIApi, savedK8sAPI, savedThreshold, savedKey := CSIApi, K8sAPI, ArrayConnectivityConnectionLossThreshold, PodmonTaintKey
	defer func() {
		CSIApi, K8sAPI, ArrayConnectivityConnectionLossThreshold, PodmonTaintKey = savedCSIApi, savedK8sAPI, savedThreshold, savedKey
	}()
	ArrayConnectivityConnectionLossThreshold = 1
	PodmonTaintKey = "vxflexos.podmon.storage.dell.com"
	csiMock, k8sMock, node, cm := newConnectivityTestNode(t)
	csiMock.ConnectivityUnknownDueToError = true
	if err := taintNode(node.ObjectMeta.Name, PodmonTaintKey, false); err != nil {
		t.Fatal(err)
	}
	n, _ := k8sMock.GetNode(context.Background(), node.ObjectMeta.Name)
	if cm.nodeModeCleanupPods(n) {
		t.Fatal("expected taint kept when the driver failed to query the node ('due to <err>'), even with no tracked volumes")
	}
}

func TestNodeTaintRemovedAfterRestartWhenNoVolumesTracked(t *testing.T) {
	savedCSIApi, savedK8sAPI, savedThreshold, savedKey := CSIApi, K8sAPI, ArrayConnectivityConnectionLossThreshold, PodmonTaintKey
	defer func() {
		CSIApi, K8sAPI, ArrayConnectivityConnectionLossThreshold, PodmonTaintKey = savedCSIApi, savedK8sAPI, savedThreshold, savedKey
	}()
	ArrayConnectivityConnectionLossThreshold = 3
	PodmonTaintKey = "powermax.podmon.storage.dell.com"
	csiMock, k8sMock, node, cm := newConnectivityTestNode(t)
	// PowerMax driver returns Connected=false with "connectivity unknown" when no volume IDs are provided
	csiMock.ValidateVolumeHostConnectivityResponse.Connected = false
	csiMock.ConnectivityUnknownWithoutVolumeIDs = true
	if err := taintNode(node.ObjectMeta.Name, PodmonTaintKey, false); err != nil {
		t.Fatal(err)
	}
	n, _ := k8sMock.GetNode(context.Background(), node.ObjectMeta.Name)

	// Simulate restart on a tainted node with no tracked pods: PodKeyMap and arrayProbeVolumeIDs are empty
	for i := 0; i < ArrayConnectivityConnectionLossThreshold-1; i++ {
		if cm.nodeModeCleanupPods(n) {
			t.Fatalf("expected taint kept until recovery threshold on poll %d", i+1)
		}
	}
	if !cm.nodeModeCleanupPods(n) {
		t.Fatal("expected taint removed on restart after recovery threshold when there are no tracked volumes to protect")
	}
	n, _ = k8sMock.GetNode(context.Background(), node.ObjectMeta.Name)
	if nodeHasTaint(n, PodmonTaintKey, v1.TaintEffectNoSchedule) {
		t.Fatal("expected taint removed from node after restart with no tracked volumes")
	}
}

func TestNodeTaintRemovedWithTrackedVolumeIDsWhenDriverNeedsThem(t *testing.T) {
	savedCSIApi, savedK8sAPI, savedThreshold, savedKey, savedDriver := CSIApi, K8sAPI, ArrayConnectivityConnectionLossThreshold, PodmonTaintKey, Driver
	defer func() {
		CSIApi, K8sAPI, ArrayConnectivityConnectionLossThreshold, PodmonTaintKey, Driver = savedCSIApi, savedK8sAPI, savedThreshold, savedKey, savedDriver
	}()
	Driver = new(PMaxDriver)
	ArrayConnectivityConnectionLossThreshold = 1
	PodmonTaintKey = "powermax.podmon.storage.dell.com"
	csiMock, k8sMock, node, cm := newConnectivityTestNode(t)
	csiMock.ValidateVolumeHostConnectivityResponse.Connected = false
	csiMock.ConnectivityUnknownWithoutVolumeIDs = true
	if err := taintNode(node.ObjectMeta.Name, PodmonTaintKey, false); err != nil {
		t.Fatal(err)
	}

	// Add running pod to k8sMock (the customer scenario: running pod on this node)
	pod := &v1.Pod{}
	pod.ObjectMeta.Namespace, pod.ObjectMeta.Name, pod.Spec.NodeName = "ns", "pod1", node.ObjectMeta.Name
	pod.ObjectMeta.UID = "uid1"
	pod.Status.HostIP = NodeIP
	pod.Status.Phase = v1.PodRunning
	k8sMock.AddPod(pod)

	cm.PodKeyMap.Store("ns/pod1", &NodePodInfo{
		Pod:     pod,
		PodUID:  "uid1",
		Mounts:  []MountPathVolumeInfo{{VolumeID: "vol-mount"}},
		Devices: []BlockPathVolumeInfo{{VolumeID: "vol-block"}},
	})

	n, _ := k8sMock.GetNode(context.Background(), node.ObjectMeta.Name)
	// When driver is not connected, taint must be retained even with tracked volume IDs
	if cm.nodeModeCleanupPods(n) {
		t.Fatal("expected taint retained when tracked volumes are present but driver is disconnected")
	}
	req := csiMock.LastValidateVolumeHostConnectivityRequest
	if req == nil || len(req.GetVolumeIds()) != 2 {
		t.Fatalf("expected the tracked mount and block volume IDs in the probe, got %v", req)
	}

	// Now driver reports connected for the tracked volume IDs
	csiMock.ValidateVolumeHostConnectivityResponse.Connected = true
	n, _ = k8sMock.GetNode(context.Background(), node.ObjectMeta.Name)
	if !cm.nodeModeCleanupPods(n) {
		t.Fatal("expected taint removed when driver confirms connectivity for tracked volume IDs")
	}
}

func TestNodeTaintRetainedUntilConnectivityConfirmedRepeatedly(t *testing.T) {
	savedCSIApi, savedK8sAPI, savedThreshold, savedKey := CSIApi, K8sAPI, ArrayConnectivityConnectionLossThreshold, PodmonTaintKey
	defer func() {
		CSIApi, K8sAPI, ArrayConnectivityConnectionLossThreshold, PodmonTaintKey = savedCSIApi, savedK8sAPI, savedThreshold, savedKey
	}()
	ArrayConnectivityConnectionLossThreshold = 3
	PodmonTaintKey = "vxflexos.podmon.storage.dell.com"
	csiMock, k8sMock, node, cm := newConnectivityTestNode(t)
	if err := taintNode(node.ObjectMeta.Name, PodmonTaintKey, false); err != nil {
		t.Fatal(err)
	}
	tainted := func() bool {
		n, _ := k8sMock.GetNode(context.Background(), node.ObjectMeta.Name)
		return nodeHasTaint(n, PodmonTaintKey, v1.TaintEffectNoSchedule)
	}
	cleanup := func() bool {
		n, _ := k8sMock.GetNode(context.Background(), node.ObjectMeta.Name)
		return cm.nodeModeCleanupPods(n)
	}
	step := func(connected, probeErr, wantRemoved bool) {
		t.Helper()
		csiMock.ValidateVolumeHostConnectivityResponse.Connected = connected
		csiMock.InducedErrors.ValidateVolumeHostConnectivity = probeErr
		if got := cleanup(); got != wantRemoved || tainted() == wantRemoved {
			t.Fatalf("connected=%t probeErr=%t: cleanup returned %t, tainted=%t, want removed=%t", connected, probeErr, got, tainted(), wantRemoved)
		}
	}

	step(false, false, false)
	step(false, false, false)
	step(true, false, false)
	step(true, false, false)
	step(false, false, false)
	step(true, false, false)
	step(true, false, false)
	step(true, true, false)
	step(true, false, false)
	step(true, false, false)
	step(true, false, true)
}
