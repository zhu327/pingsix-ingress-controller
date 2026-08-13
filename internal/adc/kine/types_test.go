package kine

import (
	"testing"
)

func TestPassiveCheckValidate(t *testing.T) {
	tests := []struct {
		name    string
		check   *PassiveCheck
		wantErr bool
	}{
		{
			name: "valid full configuration",
			check: &PassiveCheck{
				Type: PassiveCheckTypeHTTP,
				Healthy: &PassiveHealthy{
					HTTPStatuses: []uint32{200, 201},
					Successes:    5,
				},
				Unhealthy: &PassiveUnhealthy{
					HTTPStatuses: []uint32{429, 500, 503},
					HTTPFailures: 5,
					TCPFailures:  2,
					Timeouts:     7,
				},
			},
			wantErr: false,
		},
		{
			name: "successes exceeds threshold",
			check: &PassiveCheck{
				Healthy: &PassiveHealthy{
					Successes: 255,
				},
			},
			wantErr: true,
		},
		{
			name: "tcp_failures exceeds threshold",
			check: &PassiveCheck{
				Unhealthy: &PassiveUnhealthy{
					TCPFailures: 255,
				},
			},
			wantErr: true,
		},
		{
			name: "timeouts exceeds threshold",
			check: &PassiveCheck{
				Unhealthy: &PassiveUnhealthy{
					Timeouts: 255,
				},
			},
			wantErr: true,
		},
		{
			name: "http_failures exceeds threshold",
			check: &PassiveCheck{
				Unhealthy: &PassiveUnhealthy{
					HTTPFailures: 255,
				},
			},
			wantErr: true,
		},
		{
			name: "http_statuses out of range high",
			check: &PassiveCheck{
				Healthy: &PassiveHealthy{
					HTTPStatuses: []uint32{600},
				},
			},
			wantErr: true,
		},
		{
			name: "http_statuses out of range low",
			check: &PassiveCheck{
				Healthy: &PassiveHealthy{
					HTTPStatuses: []uint32{199},
				},
			},
			wantErr: true,
		},
		{
			name: "http_statuses duplicated",
			check: &PassiveCheck{
				Unhealthy: &PassiveUnhealthy{
					HTTPStatuses: []uint32{200, 200},
				},
			},
			wantErr: true,
		},
		{
			name: "empty http_statuses allowed",
			check: &PassiveCheck{
				Healthy:   &PassiveHealthy{},
				Unhealthy: &PassiveUnhealthy{},
			},
			wantErr: false,
		},
		{
			name: "zero thresholds allowed",
			check: &PassiveCheck{
				Healthy: &PassiveHealthy{
					Successes: 0,
				},
				Unhealthy: &PassiveUnhealthy{
					TCPFailures:  0,
					Timeouts:     0,
					HTTPFailures: 0,
				},
			},
			wantErr: false,
		},
		{
			name:    "nil healthy and unhealthy",
			check:   &PassiveCheck{},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.check.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("PassiveCheck.Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestHealthCheckValidate(t *testing.T) {
	tests := []struct {
		name    string
		check   *HealthCheck
		wantErr bool
	}{
		{
			name:    "both active and passive nil",
			check:   &HealthCheck{},
			wantErr: false,
		},
		{
			name: "active only",
			check: &HealthCheck{
				Active: &ActiveCheck{
					Type: ActiveCheckTypeHTTP,
					Unhealthy: &Unhealthy{
						HTTPFailures: 5,
					},
				},
			},
			wantErr: false,
		},
		{
			name: "passive only",
			check: &HealthCheck{
				Passive: &PassiveCheck{
					Type: PassiveCheckTypeHTTP,
					Healthy: &PassiveHealthy{
						Successes: 5,
					},
				},
			},
			wantErr: false,
		},
		{
			name: "both active and passive with invalid passive",
			check: &HealthCheck{
				Active: &ActiveCheck{
					Type: ActiveCheckTypeHTTP,
				},
				Passive: &PassiveCheck{
					Healthy: &PassiveHealthy{
						Successes: 255,
					},
				},
			},
			wantErr: true,
		},
		{
			name: "active invalid",
			check: &HealthCheck{
				Active: &ActiveCheck{
					Unhealthy: &Unhealthy{},
				},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.check.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("HealthCheck.Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}
