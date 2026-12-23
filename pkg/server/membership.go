package server

import (
	"context"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/component-base/version"

	"github.com/kubeclipper/kubeclipper/pkg/logger"
	"github.com/kubeclipper/kubeclipper/pkg/membership"
)

func (s *APIServer) renewServer(ctx context.Context, id string, uid *string) error {
	old, err := s.leaseOperator.GetLeaseWithNamespace(ctx, id, membership.Namespace)
	if err != nil {
		return err
	}
	entry, err := membership.Decode(old, time.Now())
	if err != nil {
		return err
	}
	if *uid == "" {
		*uid = entry.UID
	}
	if entry.UID != *uid {
		return fmt.Errorf("server registration replaced")
	}
	if entry.Phase == membership.Draining {
		return nil
	}
	next := old.DeepCopy()
	next.Annotations["kubeclipper.io/version"] = version.Get().GitVersion
	now := metav1.NewMicroTime(time.Now())
	next.Spec.RenewTime = &now
	_, err = s.leaseOperator.UpdateLease(ctx, next)
	return err
}

const (
	renewTimeout      = 5 * time.Second
	heartbeatInterval = 15 * time.Second
)

func (s *APIServer) serverHeartbeat(ctx context.Context, id string) {
	var uid string
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			call, cancel := context.WithTimeout(ctx, renewTimeout)
			err := s.renewServer(call, id, &uid)
			cancel()
			if err != nil {
				logger.Warnf("renew server %s: %v", id, err)
				timer.Reset(renewTimeout)
			} else {
				timer.Reset(heartbeatInterval)
			}
		}
	}
}
