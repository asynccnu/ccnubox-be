package producer

import (
	"errors"
	"testing"

	"github.com/IBM/sarama"
	"github.com/asynccnu/ccnubox-be/common/pkg/logger/zapx"
	"github.com/asynccnu/ccnubox-be/common/pkg/metricsx"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"
)

// Only Config and Closed are needed by the non-idempotent producer constructor.
// Any unexpected broker access or message send must fail the test.
type producerInitClient struct {
	sarama.Client
	config *sarama.Config
	closed bool
}

func (c *producerInitClient) Config() *sarama.Config { return c.config }
func (c *producerInitClient) Closed() bool           { return c.closed }

func TestNewSaramaProducerInitialization(t *testing.T) {
	l := zapx.NewZapLogger(zap.NewNop())
	testProducerInitialization(t, func(client sarama.Client) (Producer, error) {
		return NewSaramaProducer(client, l)
	})
}

func TestNewInstrumentedSaramaProducerInitialization(t *testing.T) {
	metrics := metricsx.NewWithRegisterer(prometheus.NewRegistry(), "producer_init_test")
	l := zapx.NewZapLogger(zap.NewNop())
	testProducerInitialization(t, func(client sarama.Client) (Producer, error) {
		return NewInstrumentedSaramaProducer(client, l, metrics)
	})
}

func testProducerInitialization(t *testing.T, newProducer func(sarama.Client) (Producer, error)) {
	t.Helper()

	t.Run("closed client", func(t *testing.T) {
		cfg := sarama.NewConfig()
		cfg.Producer.Return.Successes = true
		client := &producerInitClient{config: cfg, closed: true}
		p, err := newProducer(client)
		if p != nil || !errors.Is(err, sarama.ErrClosedClient) {
			t.Fatalf("expected nil producer and preserved ErrClosedClient, got %v, %v", p, err)
		}
	})

	t.Run("invalid synchronous producer config", func(t *testing.T) {
		cfg := sarama.NewConfig()
		cfg.Producer.Return.Successes = false
		client := &producerInitClient{config: cfg}
		p, err := newProducer(client)
		var configErr sarama.ConfigurationError
		if p != nil || !errors.As(err, &configErr) {
			t.Fatalf("expected nil producer and preserved configuration error, got %v, %v", p, err)
		}
	})

	t.Run("valid configuration", func(t *testing.T) {
		cfg := sarama.NewConfig()
		cfg.Producer.Return.Successes = true
		client := &producerInitClient{config: cfg}
		p, err := newProducer(client)
		if p == nil || err != nil {
			t.Fatalf("expected a usable producer, got %v, %v", p, err)
		}
		if err := p.Close(); err != nil {
			t.Fatalf("close producer: %v", err)
		}
	})
}
