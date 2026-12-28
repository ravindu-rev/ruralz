// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockgrpc

import (
	"fmt"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/reflection/grpc_reflection_v1alpha"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
)

// Health is an answer of grpc.health.v1.
type Health int32

// Answers of the health service, by their numbers.
const (
	HealthUnknown        = Health(grpc_health_v1.HealthCheckResponse_UNKNOWN)
	HealthServing        = Health(grpc_health_v1.HealthCheckResponse_SERVING)
	HealthNotServing     = Health(grpc_health_v1.HealthCheckResponse_NOT_SERVING)
	HealthServiceUnknown = Health(grpc_health_v1.HealthCheckResponse_SERVICE_UNKNOWN)
)

// healthService is the health service of a server.
type healthService struct{ srv *health.Server }

// newHealth returns a service that serves as a whole and knows no other name.
func newHealth() *healthService { return &healthService{srv: health.NewServer()} }

func (h *healthService) register(s *grpc.Server) { grpc_health_v1.RegisterHealthServer(s, h.srv) }

// SetHealth says what the health service answers for service, whose empty name
// is the server as a whole. The server needs Config.Health.
func (s *Server) SetHealth(service string, h Health) {
	s.health.srv.SetServingStatus(service, grpc_health_v1.HealthCheckResponse_ServingStatus(h))
}

// described are the services of a descriptor set as the reflection service lists
// them.
type described map[string]grpc.ServiceInfo

// GetServiceInfo returns the services.
func (d described) GetServiceInfo() map[string]grpc.ServiceInfo { return d }

// reflect serves reflection over the files of data.
func reflect(s *grpc.Server, data []byte) error {
	var set descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal(data, &set); err != nil {
		return fmt.Errorf("mockgrpc: descriptors: %w", err)
	}
	files, err := protodesc.NewFiles(&set)
	if err != nil {
		return fmt.Errorf("mockgrpc: descriptors: %w", err)
	}
	list := described{}
	files.RangeFiles(func(f protoreflect.FileDescriptor) bool {
		for i := range f.Services().Len() {
			list[string(f.Services().Get(i).FullName())] = grpc.ServiceInfo{}
		}
		return true
	})
	o := reflection.ServerOptions{Services: list, DescriptorResolver: files}
	grpc_reflection_v1.RegisterServerReflectionServer(s, reflection.NewServerV1(o))
	grpc_reflection_v1alpha.RegisterServerReflectionServer(s, reflection.NewServer(o))
	return nil
}
