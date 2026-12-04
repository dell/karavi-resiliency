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
	"errors"
	"fmt"
	"os"
	"podmon/internal/criapi"
	"podmon/internal/k8sapi"
	"podmon/internal/tools"
	"strings"
	"time"

	"github.com/dell/csmlog"
	"github.com/dell/gofsutil"
	"github.com/container-storage-interface/spec/lib/go/csi"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/watch"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// APICheckInterval interval to wait before calling node API after successful call
var APICheckInterval = NodeAPIInterval

// APICheckRetryTimeout retry wait after failure
var APICheckRetryTimeout = ShortTimeout

// APICheckFirstTryTimeout retry wait after the first failure
var APICheckFirstTryTimeout = MediumTimeout

// APIMonitorWait a function reference that can control the API monitor loop
var APIMonitorWait = internalAPIMonitorWait

// TaintCountDelay delays pod cleanup until at least TaintCountDelay iterations of the apiMonitorLoop have executed,
// giving the node time to stabalize (e.g. kubelet reconcile with API server) before initiating cleanup.
var TaintCountDelay = 4

// NodeIP is used to determine that pods needing cleanup are already executing on the correct node
var NodeIP string

// StartAPIMonitor checks API connectivity by pinging the indicated (self) node
func StartAPIMonitor(api k8sapi.K8sAPI, firstTimeout, retryTimeout, interval time.Duration, waitFor func(interval time.Duration) bool) error {
	nodeName := os.Getenv("KUBE_NODE_NAME")
	if nodeName == "" {
		err := errors.New("KUBE_NODE_NAME environment variable must be set")
		csmlog.Errorf("%s", err.Error())
		return err
	}

	pm := &PodMonitor
	fn := func() {
		pm.apiMonitorLoop(api, nodeName, firstTimeout, retryTimeout, interval, waitFor)
	}
	// Start a thread for the API monitor
	go fn()
	return nil
}

func (pm *PodMonitorType) apiMonitorLoop(api k8sapi.K8sAPI, nodeName string, firstTimeout, retryTimeout, interval time.Duration, waitFor func(interval time.Duration) bool) {
	pm.APIConnected = true
	taintCount := 0
	for {
		// Retrieve our Node's state
		node, err := api.GetNodeWithTimeout(firstTimeout, nodeName)
		if err != nil {
			for i := 0; i < 3; i++ {
				time.Sleep(APICheckRetryTimeout)
				_, err = api.GetNodeWithTimeout(retryTimeout, nodeName)
				if err == nil {
					break
				}
			}
			if err != nil && pm.APIConnected {
				f := map[string]interface{}{
					"NodeID": nodeName,
					"Error":  err.Error(),
				}
				csmlog.WithFields(f).Info("Lost API connectivity from node")
				pm.APIConnected = false
				taintCount = 0
			}
		} else {
			for _, addr := range node.Status.Addresses {
				if addr.Type == v1.NodeInternalIP {
					NodeIP = addr.Address
				}
			}

			// No Error - we are connected to APIService
			if !pm.APIConnected {
				f := map[string]interface{}{
					"NodeID": nodeName,
				}
				csmlog.WithFields(f).Info("API connectivity restored to node")
				pm.APIConnected = true

			}
			// If our node is tainted, we need to clean it up
			if nodeHasTaint(node, PodmonTaintKey, v1.TaintEffectNoSchedule) {
				taintCount = taintCount + 1
				// Delay the first few intervals if necessary to give the node time to stabalize
				if taintCount >= TaintCountDelay {
					if pm.nodeModeCleanupPods(node) {
						taintCount = 0
					}
				} else {
					csmlog.Infof("Waiting on node to stabalize: %d", taintCount)
				}
			} else {
				if taintCount > 0 {
					csmlog.Error("********** taint manually removed **********")
				}
			}
		}
		if stopLoop := waitFor(interval); stopLoop {
			break
		}
	}
}

func internalAPIMonitorWait(interval time.Duration) bool {
	time.Sleep(interval)
	return false
}

// nodeModePodHandler handles node mode functionality when a pod event happens.
func (pm *PodMonitorType) nodeModePodHandler(pod *v1.Pod, eventType watch.EventType) error {
	ctx, cancel := K8sAPI.GetContext(LongTimeout)
	defer cancel()
	// Copy the pod
	pod = pod.DeepCopy()
	podKey := getPodKey(pod)
	// Check that this pod belongs to our node
	nodeName := os.Getenv("KUBE_NODE_NAME")
	driverNamespace := os.Getenv("MY_POD_NAMESPACE")
	if driverNamespace == pod.ObjectMeta.Namespace {
		// driver pod, no need to protect at node
		return nil
	}

	fields := make(map[string]interface{})
	fields["Namespace"] = pod.ObjectMeta.Namespace
	fields["PodName"] = pod.ObjectMeta.Name
	fields["PodUID"] = string(pod.ObjectMeta.UID)
	fields["Node"] = pod.Spec.NodeName
	fields["EventType"] = eventType
	csmlog.WithFields(fields).Infof("nodeModePodHandler")
	if nodeName == pod.Spec.NodeName {
		if eventType == watch.Added || eventType == watch.Modified {
			// If so, record the pod watch object so later we can check status of the mounts
			podInfo := &NodePodInfo{
				Pod:     pod,
				PodUID:  string(pod.ObjectMeta.UID),
				Mounts:  make([]MountPathVolumeInfo, 0),
				Devices: make([]BlockPathVolumeInfo, 0),
			}
			csmlog.WithFields(fields).Infof("podMonitorHandler-node:  message %s reason %s event %v",
				pod.Status.Message, pod.Status.Reason, eventType)

			// See if there is already an entry, and if so, make sure we don't save result if fewer devices
			var existingVolumeCount int
			var existingDeviceCount int
			existingEntry, ok := pm.PodKeyMap.Load(podKey)
			if ok {
				nodePodInfo := existingEntry.(*NodePodInfo)
				existingVolumeCount = len(nodePodInfo.Mounts)
				existingDeviceCount = len(nodePodInfo.Devices)
			}

			// Scan for mounts
			csiVolumesPath := fmt.Sprintf(CSIVolumePathFormat, string(pod.ObjectMeta.UID))
			csmlog.Debugf("csiVolumesPath: %s", csiVolumesPath)
			volumeEntries, err := os.ReadDir(csiVolumesPath)
			if err != nil && !os.IsNotExist(err) {
				csmlog.WithFields(fields).Errorf("Couldn't read directory %s: %s", csiVolumesPath, err.Error())
				return err
			}

			for _, volumeEntry := range volumeEntries {
				pvName := volumeEntry.Name()
				csmlog.Debugf("mount pvName %s", pvName)
				pv, err := K8sAPI.GetPersistentVolume(ctx, pvName)
				if err != nil {
					csmlog.Errorf("Couldn't read mount PV %s: %s", pvName, err.Error())
				} else {
					volumeID := pv.Spec.CSI.VolumeHandle
					mountPath := csiVolumesPath + "/" + pvName + "/mount"
					mountPathVolumeInfo := MountPathVolumeInfo{
						Path:     mountPath,
						VolumeID: volumeID,
						PVName:   pvName,
					}
					csmlog.WithFields(fields).Infof("Adding mountPathVolumeInfo %v", mountPathVolumeInfo)
					podInfo.Mounts = append(podInfo.Mounts, mountPathVolumeInfo)
				}
			}

			// Scan for block devices
			csiDevicesPath := fmt.Sprintf(CSIDevicePathFormat, string(pod.ObjectMeta.UID))
			csmlog.Infof("csiDevicesPath: %s", csiDevicesPath)
			deviceEntries, err := os.ReadDir(csiDevicesPath)
			if err != nil && !os.IsNotExist(err) {
				csmlog.WithFields(fields).Errorf("Couldn't read directory %s: %s", csiDevicesPath, err.Error())
				return err
			}
			for _, deviceEntry := range deviceEntries {
				pvName := deviceEntry.Name()
				csmlog.Debugf("dev pvName %s", pvName)
				pv, err := K8sAPI.GetPersistentVolume(ctx, pvName)
				if err != nil {
					csmlog.Errorf("Couldn't read block PV %s: %s", pvName, err.Error())
				} else {
					volumeID := pv.Spec.CSI.VolumeHandle
					mountPath := csiDevicesPath + "/" + pvName
					blockPathVolumeInfo := BlockPathVolumeInfo{
						Path:     mountPath,
						VolumeID: volumeID,
						PVName:   pvName,
					}
					csmlog.WithFields(fields).Infof("Add blockPathVolumeInfo %v", blockPathVolumeInfo)
					podInfo.Devices = append(podInfo.Devices, blockPathVolumeInfo)
				}
			}

			// Save the podname key to NodePodInfo object. These are used to eventually cleanup.
			// Don't save an entry if the volume or device counts are lower than what we already have
			if len(podInfo.Mounts) >= existingVolumeCount && len(podInfo.Devices) >= existingDeviceCount {
				csmlog.WithFields(fields).Infof("Storing podInfo %d mounts %d devices", len(podInfo.Mounts), len(podInfo.Devices))
				pm.PodKeyMap.Store(podKey, podInfo)
			} else {
				csmlog.WithFields(fields).Infof("Skipped Storing podInfo %d mounts %d devices", len(podInfo.Mounts), len(podInfo.Devices))
			}
		}
		if eventType == watch.Deleted {
			// Do not delete a NodePodInfo structure (which is used to cleanup pods)
			// if our node is currently tainted. We could be in a situation where
			// the pod force delete finished and the event propogated while we were cleaning up.
			node, err := K8sAPI.GetNodeWithTimeout(MediumTimeout, nodeName)
			if err == nil && !nodeHasTaint(node, PodmonTaintKey, v1.TaintEffectNoSchedule) {
				pm.PodKeyMap.Delete(podKey)
			}
		}
	}
	return nil
}

// MountPathVolumeInfo holds the mount path and volume information
type MountPathVolumeInfo struct {
	Path     string
	VolumeID string
	PVName   string
}

// BlockPathVolumeInfo holds the block path and volume information
type BlockPathVolumeInfo struct {
	Path     string
	VolumeID string
	PVName   string
}

// NodePodInfo information used for monitoring a node
type NodePodInfo struct { // information we keep on hand about a pod
	Pod     *v1.Pod               // Copy of the pod itself
	PodUID  string                // Pod user id
	Mounts  []MountPathVolumeInfo // information about a mount
	Devices []BlockPathVolumeInfo // information about raw block devices
}

// nodeModeCleanupPods attempts cleanup of all the pods that were registered from the pod Watcher nodeModePodHandler
// Returns true if taint was removed, false if taint should remain.
func (pm *PodMonitorType) nodeModeCleanupPods(node *v1.Node) bool {
	crictx, cricancel := K8sAPI.GetContext(ShortTimeout)
	defer cricancel()
	// Using CRI, get the pod information
	containerInfos, err := getContainers(crictx)
	if err != nil {
		csmlog.Errorf("Could not get container information: %s", err)
	} else {
		for _, value := range containerInfos {
			csmlog.Infof("ContainerInfo %+v\n", *value)
		}
	}
	// Retrieve the podKeys we've been watching for our node
	ctx, cancel := K8sAPI.GetContext(MediumTimeout)
	defer cancel()
	removeTaint := true
	podKeys := make([]string, 0)
	podKeysSkipped := make([]string, 0)
	podKeysWithError := make([]string, 0)
	podInfos := make([]*NodePodInfo, 0)
	volumeIDs := make(map[string]bool)
	// This function executed for each registered pod to categorize it a) to be cleaned, or b) skipped because it is possibly executing
	fn := func(key, value interface{}) bool {
		podKey := key.(string)
		podInfo := value.(*NodePodInfo)
		for _, m := range podInfo.Mounts {
			volumeIDs[m.VolumeID] = true
		}
		for _, d := range podInfo.Devices {
			volumeIDs[d.VolumeID] = true
		}

		// Check containers to make sure they're not running. This uses the containerInfos map obtained above.
		pod := podInfo.Pod

		// ignore volumeless pods if needed
		if IgnoreVolumelessPods && len(podInfo.Mounts) == 0 && len(podInfo.Devices) == 0 {
			csmlog.Infof("IgnoreVolumelessPods %t mount %d device %d", IgnoreVolumelessPods, len(podInfo.Mounts), len(podInfo.Devices))
			return true
		}

		// Ignore pods that should be running on this node according to K8S API
		podNamespace, podName := splitPodKey(podKey)
		currentPod, err := K8sAPI.GetPod(ctx, podNamespace, podName)
		if err != nil {
			csmlog.Errorf("Could not retrieve pod %s: %s", podKey, err.Error())
		} else {
			podHostIP := currentPod.Status.HostIP
			csmlog.Debugf("checking podHostIP %s == NodeIP %s podPhase %v", podHostIP, NodeIP, currentPod.Status.Phase)
			if podHostIP == NodeIP {
				switch currentPod.Status.Phase {
				case v1.PodPending:
					csmlog.Infof("Ignoring cleanup of pending pod that should be running on this node: %s %s", podKey, NodeIP)
					return true
				case v1.PodRunning:
					csmlog.Infof("Ignoring cleanup of running pod that should be running on this node: %s %s", podKey, NodeIP)
					return true
				default:
					csmlog.Infof("Pod %s phase %s will attempt cleanup", podKey, currentPod.Status.Phase)
				}
			}
		}

		// Pods that should no longer be running but are still executing will block removal of the taint
		for _, containerStatus := range pod.Status.ContainerStatuses {
			containerID := containerStatus.ContainerID
			cid := strings.Split(containerID, "//")
			if len(cid) > 1 && containerInfos[cid[1]] != nil {
				csmlog.Debugf("cid %v", cid[1])
				containerInfo := containerInfos[cid[1]]
				if containerInfo.State == cri.ContainerState_CONTAINER_RUNNING || containerInfo.State == cri.ContainerState_CONTAINER_CREATED {
					csmlog.Infof("Skipping pod %s cleanup because container %v still executing", podKey, containerInfo)
					podKeysSkipped = append(podKeysSkipped, podKey)
					return true
				}
			}
		}

		// Check to make sure the pod has been deleted, or still exists
		namespace, name := splitPodKey(podKey)
		currentPod, err = K8sAPI.GetPod(ctx, namespace, name)
		if err == nil {
			// We retrieve a pod for the namespace/name... see if same one
			currentUID := string(currentPod.ObjectMeta.UID)
			if currentUID == podInfo.PodUID {
				// same pod UID still exists, so we cannot clean it up
				// it may not have been successfully processed on controller podmon
				podKeysSkipped = append(podKeysSkipped, podKey)
				return true
			}
		} else {
			csmlog.Infof("Could not retrieve pod %s: %s", podKey, err.Error())
		}
		// Add pod to list to be cleaned up
		podKeys = append(podKeys, podKey)
		podInfos = append(podInfos, podInfo)
		return true
	}
	pm.PodKeyMap.Range(fn)
	if len(volumeIDs) > 0 {
		pm.arrayProbeVolumeIDs = pm.arrayProbeVolumeIDs[:0]
		for id := range volumeIDs {
			if id != "" {
				pm.arrayProbeVolumeIDs = append(pm.arrayProbeVolumeIDs, id)
			}
		}
	} else {
		pm.arrayProbeVolumeIDs = nil
	}
	csmlog.Infof("pods skipped for cleanup because still present or container executing: %v", podKeysSkipped)
	csmlog.Infof("pods to be cleaned up: %v", podKeys)
	for i := 0; i < len(podKeys); i++ {
		err := pm.nodeModeCleanupPod(podKeys[i], podInfos[i])
		if err != nil {
			podKeysWithError = append(podKeysWithError, podKeys[i])
			// Abort removing the taint since we didn't clean up
			removeTaint = false
		} else {
			// Remove the NodePodInfo structure as it was successfully cleaned up
			pm.PodKeyMap.Delete(podKeys[i])
		}
	}
	// Don't remove the taint if we had an error cleaning up a pod, or we skipped a pod because
	// it was still present. Instead we will do another cleanup cycle.
	if removeTaint && len(podKeysSkipped) == 0 && len(podKeysWithError) == 0 {
		if !pm.nodeHasArrayConnectivity(node) {
			pm.arrayRecoveryCount = 0
			csmlog.Infof("Node %s array connectivity not confirmed - taint not removed - cleanup will be retried", node.ObjectMeta.Name)
			return false
		}
		pm.arrayRecoveryCount++
		if pm.arrayRecoveryCount < ArrayConnectivityConnectionLossThreshold {
			csmlog.Infof("Node %s array connectivity confirmed %d of %d consecutive times - taint not removed yet - cleanup will be retried",
				node.ObjectMeta.Name, pm.arrayRecoveryCount, ArrayConnectivityConnectionLossThreshold)
			return false
		}
		if err := taintNode(node.ObjectMeta.Name, PodmonTaintKey, true); err != nil {
			csmlog.Errorf("Failed to remove taint against %s node: %v", node.ObjectMeta.Name, err)
			return false
		}
		pm.arrayRecoveryCount = 0
		pm.arrayProbeVolumeIDs = nil
		csmlog.Infof("Cleanup of pods complete: %v", podKeys)
		return true
	}

	pm.arrayRecoveryCount = 0
	csmlog.Infof("pods skipped for cleanup because still present or container executing: %v", podKeysSkipped)
	csmlog.Infof("pods with cleanup errors: %v", podKeysWithError)
	csmlog.Info("Couldn't completely cleanup node- taint not removed- cleanup will be retried, or a manual reboot is advised")
	return false
}

// nodeHasArrayConnectivity returns true if the driver confirms the node is connected to the array,
// or if the CSI extensions are not present. It returns false when the node is not connected or
// connectivity could not be determined, so the podmon taint is retained. When the driver reports
// connectivity as unknown (e.g. PowerMax when no volume IDs are provided after a node reboot or
// podmon restart with no tracked volumes), it is distinguished from a confirmed loss of connectivity
// and does not block untainting.
func (pm *PodMonitorType) nodeHasArrayConnectivity(node *v1.Node) bool {
	if !pm.CSIExtensionsPresent {
		return true
	}
	connected, _, unknown, err := pm.callValidateVolumeHostConnectivity(node, pm.arrayProbeVolumeIDs, false)
	if err != nil {
		csmlog.Errorf("Could not determine array connectivity for node %s: %s", node.ObjectMeta.Name, err)
		return false
	}
	if !connected && unknown && len(pm.arrayProbeVolumeIDs) == 0 {
		csmlog.Infof("Driver reported connectivity unknown for node %s with no tracked volumes - allowing untaint", node.ObjectMeta.Name)
		return true
	}
	return connected
}

// RemoveDir reference to a function used to clean up directories
var RemoveDir = os.Remove

// RemoveDev reference to a function used to remove devices
var RemoveDev = os.Remove

func (pm *PodMonitorType) nodeModeCleanupPod(podKey string, podInfo *NodePodInfo) error {
	var returnErr error
	fields := make(map[string]interface{})
	fields["podKey"] = podKey
	podUID := podInfo.PodUID
	fields["podUid"] = podUID
	csmlog.WithFields(fields).Infof("Cleaning up pod")

	// Clean up volume mounts
	for _, mntInfo := range podInfo.Mounts {
		// Call NodeUnpublish volume for mount
		err := pm.callNodeUnpublishVolume(fields, mntInfo.Path, mntInfo.VolumeID)
		if err != nil && !Driver.NodeUnpublishExcludedError(err) {
			csmlog.WithFields(fields).Errorf("NodeUnpublishVolume failed: %s %s %s", mntInfo.Path, mntInfo.VolumeID, err)
			returnErr = err
		} else {
			// Upto k8s 1.24 release
			stagingDir := Driver.GetStagingMountDir(mntInfo.VolumeID, mntInfo.PVName)
			if stagingDir != "" {
				err = pm.callNodeUnstageVolume(fields, stagingDir, mntInfo.VolumeID)
				if err != nil && !Driver.NodeUnstageExcludedError(err) {
					csmlog.WithFields(fields).Errorf("NodeUnstageVolume failed: %s %s %s", mntInfo.Path, mntInfo.VolumeID, err)
					returnErr = err
				}
			}
			// For k8s 1.25 release and later
			stagingDir = Driver.GetStagingMountDirAfter125(mntInfo.VolumeID, mntInfo.PVName)
			if stagingDir != "" {
				err = pm.callNodeUnstageVolume(fields, stagingDir, mntInfo.VolumeID)
				if err != nil && !Driver.NodeUnstageExcludedError(err) {
					csmlog.WithFields(fields).Errorf("NodeUnstageVolume failed: %s %s %s", mntInfo.Path, mntInfo.VolumeID, err)
					returnErr = err
				}
			}

			privTarget := Driver.GetDriverMountDir(mntInfo.VolumeID, mntInfo.PVName, podUID)
			err = gofsutil.Unmount(context.Background(), privTarget)
			if err != nil {
				csmlog.WithFields(fields).Errorf("Could not Unmount private target: %s because: %s", privTarget, err.Error())
			}
			// Remove the private mount target to complete the cleanup.
			err = RemoveDir(privTarget)
			if err != nil && !os.IsNotExist(err) {
				csmlog.WithFields(fields).Errorf("Could not remove private target: %s because: %s", privTarget, err.Error())
				returnErr = err
			}
			// Do final driver cleanup if any.
			err = Driver.FinalCleanup(false, mntInfo.VolumeID, mntInfo.PVName, podUID)
			if err != nil {
				csmlog.WithFields(fields).Errorf("FinalCleanup failed: %s", err)
				returnErr = err
			}
		}
	}

	// Clean up raw block devices
	for _, devInfo := range podInfo.Devices {
		// Call Node unpublish for block device
		err := pm.callNodeUnpublishVolume(fields, devInfo.Path, devInfo.VolumeID)
		if err != nil && !Driver.NodeUnpublishExcludedError(err) {
			csmlog.WithFields(fields).Errorf("NodeUnpublishVolume failed: %s %s %s", devInfo.Path, devInfo.VolumeID, err)
			returnErr = err
		} else {
			stagingDir := Driver.GetStagingBlockDir(devInfo.VolumeID, devInfo.PVName)
			if stagingDir != "" {
				err = pm.callNodeUnstageVolume(fields, stagingDir, devInfo.VolumeID)
				if err != nil && !Driver.NodeUnstageExcludedError(err) {
					csmlog.WithFields(fields).Errorf("NodeUnstageVolume failed: %s %s %s", devInfo.Path, devInfo.VolumeID, err)
					returnErr = err
				}
			}

			privBlockDev := Driver.GetDriverBlockDev(devInfo.VolumeID, devInfo.PVName, podUID)
			err = tools.Unmount(privBlockDev, 0)
			if err != nil {
				csmlog.WithFields(fields).Errorf("Could not Unmount private block device: %s because: %s", privBlockDev, err.Error())
			}
			// Remove the block device to complete the cleanup
			err = RemoveDev(privBlockDev)
			if err != nil && !os.IsNotExist(err) {
				csmlog.WithFields(fields).Errorf("Could not remove block device: %s because: %s", privBlockDev, err.Error())
				returnErr = err
			}
			// Do final driver cleanup if any.
			err = Driver.FinalCleanup(true, devInfo.VolumeID, devInfo.PVName, podUID)
			if err != nil {
				csmlog.WithFields(fields).Errorf("FinalCleanup failed: %s", err)
				returnErr = err
			}
		}
	}
	if returnErr != nil {
		csmlog.WithFields(fields).Errorf("Pod cleanup failed, reason: %s", returnErr.Error())
	}

	if returnErr != nil {
		csmlog.WithFields(fields).Errorf("Pod cleanup failed, reason: %s", returnErr.Error())
	} else {
		csmlog.WithFields(fields).Infof("Pod cleanup complete")
	}

	return returnErr
}

// callNodeUnpublishVolume in the driver, log any messages, return error.
func (pm *PodMonitorType) callNodeUnpublishVolume(fields map[string]interface{}, targetPath, volumeID string) error {
	var err error
	for i := 0; i < CSIMaxRetries; i++ {
		csmlog.WithFields(fields).Infof("Calling NodeUnpublishVolume path %s volume %s", targetPath, volumeID)
		req := &csi.NodeUnpublishVolumeRequest{
			TargetPath: targetPath,
			VolumeId:   volumeID,
		}
		_, err = CSIApi.NodeUnpublishVolume(context.Background(), req)
		if err == nil {
			break
		}
		csmlog.WithFields(fields).Infof("Error calling NodeUnpublishVolume path %s volume %s: %s", targetPath, volumeID, err.Error())
		if !strings.HasSuffix(err.Error(), "pending") {
			break
		}
		time.Sleep(PendingRetryTime)
	}

	return err
}

// callNodeUnStageVolume in the driver, log any messages, return error.
func (pm *PodMonitorType) callNodeUnstageVolume(fields map[string]interface{}, targetPath, volumeID string) error {
	var err error
	for i := 0; i < CSIMaxRetries; i++ {
		csmlog.WithFields(fields).Infof("Calling NodeUnstageVolume path %s volume %s", targetPath, volumeID)
		req := &csi.NodeUnstageVolumeRequest{
			StagingTargetPath: targetPath,
			VolumeId:          volumeID,
		}
		_, err = CSIApi.NodeUnstageVolume(context.Background(), req)
		if err == nil {
			break
		}
		csmlog.WithFields(fields).Infof("Error calling NodeUnstageVolume path %s volume %s: %s", targetPath, volumeID, err.Error())
		if !strings.HasSuffix(err.Error(), "pending") {
			break
		}
		time.Sleep(PendingRetryTime)
	}
	return err
}

var getContainers = criapi.CRIClient.GetContainerInfo
