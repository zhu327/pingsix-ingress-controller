// Licensed to the Apache Software Foundation (ASF) under one
// or more contributor license agreements.  See the NOTICE file
// distributed with this work for additional information
// regarding copyright ownership.  The ASF licenses this file
// to you under the Apache License, Version 2.0 (the
// "License"); you may not use this file except in compliance
// with the License.  You may obtain a copy of the License at
//
//   http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package apisix

import (
	"context"
	"fmt"
	"os"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// EtcdServingLabelKey is the external readiness contract for PingSIX (and
	// any etcd client): only pods with this label have completed at least one
	// successful sync and may receive etcd traffic. Point the Service selector
	// at this label so clients never see a pre-sync empty store. Do not use
	// ingress-internal sync-barrier etcd keys as a cross-component protocol.
	EtcdServingLabelKey   = "ingress.pingsix.io/etcd-serving"
	EtcdServingLabelValue = "true"
)

func (d *apisixProvider) setEtcdServingLabel(ctx context.Context, serving bool) error {
	if d.kubeClient == nil {
		return fmt.Errorf("kube client is nil")
	}
	name := os.Getenv("POD_NAME")
	namespace := os.Getenv("POD_NAMESPACE")
	if name == "" || namespace == "" {
		return fmt.Errorf("POD_NAME/POD_NAMESPACE not set")
	}

	pod := &corev1.Pod{}
	nn := types.NamespacedName{Name: name, Namespace: namespace}
	if err := d.kubeClient.Get(ctx, nn, pod); err != nil {
		return fmt.Errorf("get pod %s: %w", nn, err)
	}

	current, has := pod.Labels[EtcdServingLabelKey]
	if serving {
		if has && current == EtcdServingLabelValue {
			return nil
		}
	} else if !has {
		return nil
	}

	base := pod.DeepCopy()
	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	if serving {
		pod.Labels[EtcdServingLabelKey] = EtcdServingLabelValue
	} else {
		delete(pod.Labels, EtcdServingLabelKey)
	}
	if err := d.kubeClient.Patch(ctx, pod, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("patch pod %s: %w", nn, err)
	}
	d.log.Info("updated etcd-serving label", "serving", serving, "pod", nn)
	return nil
}
