package ledger

import (
	"sync/atomic"
	"time"
)

type timingMetric struct {
	count       atomic.Uint64
	nanoseconds atomic.Int64
}

func (m *timingMetric) observe(started time.Time) {
	m.count.Add(1)
	m.nanoseconds.Add(time.Since(started).Nanoseconds())
}

func (m *timingMetric) snapshot() (uint64, int64) {
	return m.count.Load(), m.nanoseconds.Load()
}

type TimingMetrics struct {
	ReservationCount       uint64
	ReservationNanoseconds int64
	SettlementCount        uint64
	SettlementNanoseconds  int64
	ProjectLockCount       uint64
	ProjectLockNanoseconds int64
}

func (s *Store) TimingMetrics() TimingMetrics {
	reservationCount, reservationNanoseconds := s.reservationTiming.snapshot()
	settlementCount, settlementNanoseconds := s.settlementTiming.snapshot()
	projectLockCount, projectLockNanoseconds := s.projectLockTiming.snapshot()
	return TimingMetrics{
		ReservationCount: reservationCount, ReservationNanoseconds: reservationNanoseconds,
		SettlementCount: settlementCount, SettlementNanoseconds: settlementNanoseconds,
		ProjectLockCount: projectLockCount, ProjectLockNanoseconds: projectLockNanoseconds,
	}
}
