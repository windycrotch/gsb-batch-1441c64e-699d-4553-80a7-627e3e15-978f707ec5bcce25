package kafka

import (
	"encoding/json"
	"log"

	"github.com/IBM/sarama"
)

type ProducerService interface {
	GetProducer() sarama.AsyncProducer
}

func SendMessageToRecommender(service ProducerService, event any, topic string) error {
	producer := service.GetProducer()
	if producer == nil {
		log.Println("Kafka producer not configured, skipping message")
		return nil
	}

	jsonMessage, err := json.Marshal(event)
	if err != nil {
		log.Println("Failed to marshal event:", err)
		return err
	}

	msg := &sarama.ProducerMessage{
		Topic: topic,
		Value: sarama.StringEncoder(jsonMessage),
	}

	// Send the message asynchronously
	producer.Input() <- msg

	return nil
}

// CloseProducer flushes and closes the async producer. It does not signal a
// package-level channel: callers that need to wait for shutdown should rely on
// producer.Close()'s own synchronous drain guarantee.
func CloseProducer(service ProducerService) {
	producer := service.GetProducer()
	if producer == nil {
		return
	}

	if err := producer.Close(); err != nil {
		log.Printf("Failed to close producer: %v\n", err)
	}
}
