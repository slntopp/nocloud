/*
Copyright © 2021-2023 Nikita Ivanovski info@slnt-opp.xyz

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package instances

import (
	"context"
	"log"
	"time"

	"github.com/slntopp/nocloud/pkg/nocloud/rabbitmq"

	"github.com/arangodb/go-driver"
	amqp "github.com/rabbitmq/amqp091-go"
	pb "github.com/slntopp/nocloud-proto/instances"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
)

var (
	RabbitMQConn string
)

type PubSub struct {
	log  *zap.Logger
	db   *driver.Database
	rbmq rabbitmq.Connection
}

func NewPubSub(log *zap.Logger, db *driver.Database, rbmq rabbitmq.Connection) *PubSub {
	ps := &PubSub{
		log: log.Named("PubSub"), rbmq: rbmq,
	}
	if db != nil {
		ps.db = db
	}
	return ps
}

func (s *PubSub) Channel() rabbitmq.Channel {
	log := s.log.Named("Channel")

	ch, err := s.rbmq.Channel()
	if err != nil {
		log.Fatal("Failed to open a channel", zap.Error(err))
	}
	return ch
}

func (s *PubSub) TopicExchange(ch rabbitmq.Channel, name string) {
	err := ch.ExchangeDeclare(
		name, "topic", true, false, false, false, nil,
	)
	if err != nil {
		log.Fatal("Failed to declare an exchange", zap.Error(err))
	}
}

func (s *PubSub) ConsumerInit(ch rabbitmq.Channel, exchange, subtopic, col string) {
	if s.db == nil {
		log.Fatal("Failed to initialize data consumer, database is not set")
	}
	topic := exchange + "." + subtopic
	q, err := ch.QueueDeclare(
		topic, false, false, true, false, nil,
	)
	if err != nil {
		log.Fatal("Failed to declare a queue", zap.Error(err))
	}

	err = ch.QueueBind(q.Name, topic, exchange, false, nil)
	if err != nil {
		log.Fatal("Failed to bind a queue", zap.Error(err))
	}

	msgs, err := ch.Consume(q.Name, "", false, false, false, false, nil)
	if err != nil {
		log.Fatal("Failed to register a consumer", zap.Error(err))
	}
	go s.Consumer(col, msgs)
}

// updateDataQuery persists an instance data snapshot published by a driver.
//
// Payment-critical date keys (last_monitoring, next_payment_date and their
// per-resource *_last_monitoring / *_next_payment_date variants) are treated as
// monotonic: a stale writer (e.g. a monitoring tick that started before a
// renewal committed) can never move them backwards. For those keys we keep
// MAX(stored, incoming), so a paid renewal is never clobbered regardless of
// message ordering between the monitoring and billing flows. A snapshot that
// simply omits a date key keeps the stored one: the tick loaded the instance
// before the start invoice opened the period and would otherwise drop it, and
// the next tick would charge that period again.
//
// A writer that legitimately needs to move a date backwards (e.g. cancel_renew)
// sets the transient "_authoritative_dates" flag in the payload to bypass the
// guard. The flag is stripped before persisting.
//
// payment_dates_gen is bumped when an admin save changes a payment date.
// A monitoring snapshot loaded before that save carries the old generation
// and must not restore the previous dates through the MAX guard. The same
// generation still keeps the higher date, so a renewal is not rolled back.
// An authoritative payload bumps the generation so a later stale snapshot
// loses the same way.
//
// start_period_granted is kept once set. A stale snapshot that omits it would
// make a redelivered start invoice grant the period a second time. An incoming
// false clears it, which is how a refund of that invoice records the rewind.
//
// start_period_revoked is kept once set. While the incoming snapshot does not
// carry it, stored payment dates win outright: the snapshot was loaded before
// the refund and still has the paid-until dates. A later renewal loads the
// flag with the instance and may move the dates forward again.
//
// serviceId, once stored, is kept. A monitoring tick that started before the
// order finished publishes a snapshot without it and would otherwise drop the
// binding, so the next tick orders again. error is kept only until that
// binding exists: a snapshot that omits it must not clear a permanent order
// failure, and a snapshot that brings serviceId clears it.
//
// _patch stores only the keys in the payload on top of the document already
// saved. Monitoring uses it so a tick cannot replace the whole data map.
// Date guards still apply to whatever date keys the patch contains.
const updateDataQuery = `
LET raw = @data
LET force = IS_OBJECT(raw) ? raw["_authoritative_dates"] == true : false
LET patch = IS_OBJECT(raw) ? raw["_patch"] == true : false
LET incoming = IS_OBJECT(raw) ? UNSET(raw, "_authoritative_dates", "_patch") : {}
LET stored = DOCUMENT(@@collection, @key).data
LET storedData = IS_OBJECT(stored) ? stored : {}
LET inGen = IS_NUMBER(incoming.payment_dates_gen) ? incoming.payment_dates_gen : 0
LET stGen = IS_NUMBER(storedData.payment_dates_gen) ? storedData.payment_dates_gen : 0
LET staleDates = NOT force AND stGen > inGen
LET takeIncomingDates = force OR inGen > stGen
LET guards = (takeIncomingDates OR staleDates) ? {} : MERGE(APPEND([{}], (
    FOR k IN ATTRIBUTES(incoming)
        FILTER k == "last_monitoring"
            OR k == "next_payment_date"
            OR RIGHT(k, 16) == "_last_monitoring"
            OR RIGHT(k, 18) == "_next_payment_date"
        FILTER IS_NUMBER(incoming[k]) AND IS_NUMBER(storedData[k])
        RETURN { [k]: MAX([storedData[k], incoming[k]]) }
)))
LET pinnedDates = staleDates ? MERGE(APPEND([{}], (
    FOR k IN ATTRIBUTES(storedData)
        FILTER k == "last_monitoring"
            OR k == "next_payment_date"
            OR RIGHT(k, 16) == "_last_monitoring"
            OR RIGHT(k, 18) == "_next_payment_date"
        FILTER IS_NUMBER(storedData[k])
        RETURN { [k]: storedData[k] }
))) : {}
LET datesGen = staleDates ? { payment_dates_gen: stGen }
    : (force ? { payment_dates_gen: MAX([stGen, inGen]) + 1 }
        : (MAX([stGen, inGen]) > 0 ? { payment_dates_gen: MAX([stGen, inGen]) } : {}))
LET keptDates = MERGE(APPEND([{}], (
    FOR k IN ATTRIBUTES(storedData)
        FILTER k == "last_monitoring"
            OR k == "next_payment_date"
            OR RIGHT(k, 16) == "_last_monitoring"
            OR RIGHT(k, 18) == "_next_payment_date"
        FILTER IS_NUMBER(storedData[k])
        FILTER !HAS(incoming, k) OR !IS_NUMBER(incoming[k])
        RETURN { [k]: storedData[k] }
)))
LET granted = incoming.start_period_granted == false
    ? { start_period_granted: false }
    : (storedData.start_period_granted == true || incoming.start_period_granted == true
        ? { start_period_granted: true }
        : {})
LET revoked = incoming.start_period_revoked == false
    ? { start_period_revoked: false }
    : (storedData.start_period_revoked == true || incoming.start_period_revoked == true
        ? { start_period_revoked: true }
        : {})
LET freezeDates = storedData.start_period_revoked == true
    AND incoming.start_period_revoked != true
    AND incoming.start_period_revoked != false
    AND NOT force
LET frozenDates = freezeDates ? MERGE(APPEND([{}], (
    FOR k IN ATTRIBUTES(storedData)
        FILTER k == "last_monitoring"
            OR k == "next_payment_date"
            OR RIGHT(k, 16) == "_last_monitoring"
            OR RIGHT(k, 18) == "_next_payment_date"
        FILTER IS_NUMBER(storedData[k])
        RETURN { [k]: storedData[k] }
))) : {}
LET storedService = (IS_NUMBER(stored.serviceId) AND stored.serviceId > 0) ? stored.serviceId : null
LET incomingService = (IS_NUMBER(incoming.serviceId) AND incoming.serviceId > 0) ? incoming.serviceId : null
LET serviceId = storedService != null ? storedService : incomingService
LET bound = serviceId != null
LET keepError = (!bound AND IS_STRING(stored.error) AND stored.error != "" AND incoming.error == null)
    ? { error: stored.error }
    : {}
LET merged = MERGE(
    patch ? storedData : incoming,
    patch ? incoming : {},
    guards,
    keptDates,
    pinnedDates,
    granted,
    revoked,
    frozenDates,
    datesGen,
    bound ? { serviceId: serviceId } : {},
    keepError,
    { is_monitored: true }
)
FILTER IS_OBJECT(raw)
UPDATE DOCUMENT(@@collection, @key) WITH { data: bound ? UNSET(merged, "error") : merged } IN @@collection
`

func (s *PubSub) Consumer(col string, msgs <-chan amqp.Delivery) {
	log := s.log.Named(col)
	for msg := range msgs {
		var req pb.ObjectData
		err := proto.Unmarshal(msg.Body, &req)
		if err != nil {
			log.Error("Failed to unmarshal request", zap.Error(err))
			if err = msg.Ack(false); err != nil {
				log.Warn("Failed to Acknowledge the delivery while unmarshal message", zap.Error(err))
			}
			continue
		}

		db := *s.db
		ctx := context.Background()
		trID, err := db.BeginTransaction(ctx, driver.TransactionCollections{
			Exclusive: []string{col},
		}, &driver.BeginTransactionOptions{})
		if err != nil {
			log.Error("Failed to start transaction to update data", zap.Error(err))
			if err = msg.Nack(false, false); err != nil {
				log.Error("Failed to Acknowledge the delivery while start transaction to update data", zap.Error(err))
			}
			continue
		}
		ctx = driver.WithTransactionID(ctx, trID)
		c, err := db.Query(ctx, updateDataQuery, map[string]interface{}{
			"@collection": col,
			"key":         req.Uuid,
			"data":        req.Data,
		})
		if err != nil {
			_ = db.AbortTransaction(ctx, trID, &driver.AbortTransactionOptions{})
			log.Error("Failed to update data", zap.Error(err))
			if err = msg.Nack(false, false); err != nil {
				log.Warn("Failed to Acknowledge the delivery while Update db", zap.Error(err))
			}
			continue
		}
		if err := db.CommitTransaction(ctx, trID, &driver.CommitTransactionOptions{}); err != nil {
			log.Error("Failed to commit transaction to update data", zap.Error(err))
			if err = msg.Nack(false, false); err != nil {
				log.Error("Failed to Acknowledge the delivery while commit transaction to update data", zap.Error(err))
			}
			continue
		}

		log.Debug("Updated data", zap.String("type", col), zap.String("uuid", req.Uuid), zap.Any("data", req.GetData()))
		if err = c.Close(); err != nil {
			log.Warn("Error closing Driver cursor", zap.Error(err))
		}
		if err = msg.Ack(false); err != nil {
			log.Warn("Failed to Acknowledge the delivery", zap.Error(err))
		}
	}
}

type Pub func(msg *pb.ObjectData) (int, error)

func (s *PubSub) Publisher(ch rabbitmq.Channel, exchange, subtopic string) Pub {
	topic := exchange + "." + subtopic
	return func(msg *pb.ObjectData) (int, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		body, err := proto.Marshal(msg)
		if err != nil {
			return 0, err
		}
		return len(body), ch.PublishWithContext(ctx, exchange, topic, false, false, amqp.Publishing{
			DeliveryMode: amqp.Persistent,
			ContentType:  "text/plain",
			Body:         body,
		})
	}
}
