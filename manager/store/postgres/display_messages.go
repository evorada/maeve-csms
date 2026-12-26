// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

func (s *Store) SetDisplayMessage(ctx context.Context, message *store.DisplayMessage) error {
	m := message.Normalized()
	commandId, err := optionalCommandId(m.CommandId)
	if err != nil {
		return fmt.Errorf("failed to set display message: %w", err)
	}
	c := displayMessageContent(&m)
	err = s.writeQueries(ctx).CreateOrUpdateDisplayMessage(ctx, CreateOrUpdateDisplayMessageParams{
		ChargeStationID:   m.ChargeStationId,
		MessageID:         int32(m.Id),
		Priority:          c.Priority,
		State:             c.State,
		StartDateTime:     c.StartDateTime,
		EndDateTime:       c.EndDateTime,
		TransactionID:     c.TransactionID,
		Content:           c.Content,
		Language:          c.Language,
		Format:            c.Format,
		Display:           c.Display,
		SyncStatus:        m.SyncStatus,
		SyncError:         toPgText(m.SyncError),
		CommandID:         commandId,
		Source:            m.Source,
		MissingOnStation:  m.MissingOnStation,
		ReportedRequestID: toNullInt32(m.ReportedRequestId),
	})
	if err != nil {
		return fmt.Errorf("failed to set display message: %w", err)
	}
	return nil
}

// displayMessageContent is what a charge station shows of a message, as the queries take
// it.
func displayMessageContent(m *store.DisplayMessage) UpsertStationDisplayMessageParams {
	c := UpsertStationDisplayMessageParams{
		ChargeStationID: m.ChargeStationId,
		MessageID:       int32(m.Id),
		Priority:        string(m.Priority),
		TransactionID:   toPgText(m.TransactionId),
		Content:         m.Message.Content,
		Language:        toPgText(m.Message.Language),
		Format:          string(m.Message.Format),
	}
	if len(m.Display) > 0 {
		c.Display = m.Display
	}
	if m.State != nil {
		c.State = pgtype.Text{String: string(*m.State), Valid: true}
	}
	if m.StartDateTime != nil {
		c.StartDateTime = pgtype.Timestamptz{Time: *m.StartDateTime, Valid: true}
	}
	if m.EndDateTime != nil {
		c.EndDateTime = pgtype.Timestamptz{Time: *m.EndDateTime, Valid: true}
	}
	return c
}

// GetDisplayMessage reads from the primary: a station can answer before a read
// replica has the row.
func (s *Store) GetDisplayMessage(ctx context.Context, chargeStationId string, messageId int) (*store.DisplayMessage, error) {
	m, err := s.writeQueries(ctx).GetDisplayMessage(ctx, GetDisplayMessageParams{
		ChargeStationID: chargeStationId,
		MessageID:       int32(messageId),
	})
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get display message: %w", err)
	}
	return toStoreDisplayMessage(&m), nil
}

func (s *Store) ListDisplayMessages(ctx context.Context, chargeStationId string, state *store.MessageState, priority *store.MessagePriority) ([]*store.DisplayMessage, error) {
	var rows []DisplayMessage
	var err error

	// Choose the appropriate query based on filters
	if state != nil && priority != nil {
		rows, err = s.readQueries(ctx).ListDisplayMessagesByStateAndPriority(ctx, ListDisplayMessagesByStateAndPriorityParams{
			ChargeStationID: chargeStationId,
			State:           pgtype.Text{String: string(*state), Valid: true},
			Priority:        string(*priority),
		})
	} else if state != nil {
		rows, err = s.readQueries(ctx).ListDisplayMessagesByState(ctx, ListDisplayMessagesByStateParams{
			ChargeStationID: chargeStationId,
			State:           pgtype.Text{String: string(*state), Valid: true},
		})
	} else if priority != nil {
		rows, err = s.readQueries(ctx).ListDisplayMessagesByPriority(ctx, ListDisplayMessagesByPriorityParams{
			ChargeStationID: chargeStationId,
			Priority:        string(*priority),
		})
	} else {
		rows, err = s.readQueries(ctx).ListDisplayMessages(ctx, chargeStationId)
	}

	if err != nil {
		return nil, fmt.Errorf("failed to list display messages: %w", err)
	}

	result := make([]*store.DisplayMessage, len(rows))
	for i := range rows {
		result[i] = toStoreDisplayMessage(&rows[i])
	}
	return result, nil
}

func (s *Store) DeleteDisplayMessage(ctx context.Context, chargeStationId string, messageId int) error {
	err := s.writeQueries(ctx).DeleteDisplayMessage(ctx, DeleteDisplayMessageParams{
		ChargeStationID: chargeStationId,
		MessageID:       int32(messageId),
	})
	if err != nil {
		return fmt.Errorf("failed to delete display message: %w", err)
	}
	return nil
}

func (s *Store) DeleteAllDisplayMessages(ctx context.Context, chargeStationId string) error {
	err := s.writeQueries(ctx).DeleteAllDisplayMessages(ctx, chargeStationId)
	if err != nil {
		return fmt.Errorf("failed to delete all display messages: %w", err)
	}
	return nil
}

func toStoreDisplayMessage(m *DisplayMessage) *store.DisplayMessage {
	msg := &store.DisplayMessage{
		ChargeStationId: m.ChargeStationID,
		Id:              int(m.MessageID),
		Priority:        store.MessagePriority(m.Priority),
		Message: store.MessageContent{
			Content: m.Content,
			Format:  store.MessageFormat(m.Format),
		},
		OrgId:             uuidString(m.OrgID),
		SyncStatus:        m.SyncStatus,
		SyncError:         fromPgText(m.SyncError),
		CommandId:         optionalUUIDString(m.CommandID),
		Source:            m.Source,
		MissingOnStation:  m.MissingOnStation,
		ReportedRequestId: fromNullInt32(m.ReportedRequestID),
		CreatedAt:         m.CreatedAt.Time,
		UpdatedAt:         m.UpdatedAt.Time,
	}
	if len(m.Display) > 0 {
		msg.Display = json.RawMessage(m.Display)
	}

	if m.State.Valid {
		state := store.MessageState(m.State.String)
		msg.State = &state
	}
	if m.StartDateTime.Valid {
		msg.StartDateTime = &m.StartDateTime.Time
	}
	if m.EndDateTime.Valid {
		msg.EndDateTime = &m.EndDateTime.Time
	}
	if m.TransactionID.Valid {
		msg.TransactionId = &m.TransactionID.String
	}
	if m.Language.Valid {
		msg.Message.Language = &m.Language.String
	}

	return msg
}

func (s *Store) NextDisplayMessageId(ctx context.Context, stationKey string) (int, error) {
	next, err := s.readQueries(ctx).NextDisplayMessageId(ctx, stationKey)
	if err != nil {
		return 0, fmt.Errorf("next display message id of %s: %w", stationKey, err)
	}
	return int(next), nil
}

func (s *Store) UpsertStationReportedDisplayMessages(ctx context.Context, stationKey string, requestId int, reported []*store.DisplayMessage) error {
	return s.RunInTx(ctx, func(ctx context.Context) error {
		return s.upsertStationReported(ctx, stationKey, requestId, reported)
	})
}

func (s *Store) ReplaceStationReportedDisplayMessages(ctx context.Context, stationKey string, reported []*store.DisplayMessage, requestId int) error {
	return s.RunInTx(ctx, func(ctx context.Context) error {
		if err := s.upsertStationReported(ctx, stationKey, requestId, reported); err != nil {
			return err
		}
		q := s.writeQueries(ctx)
		if err := q.DeleteUnreportedStationDisplayMessages(ctx, DeleteUnreportedStationDisplayMessagesParams{
			ChargeStationID: stationKey, ReportedRequestID: int32(requestId),
		}); err != nil {
			return fmt.Errorf("removing the display messages that %s no longer reports: %w", stationKey, err)
		}
		if err := q.MarkUnreportedCsmsDisplayMessagesMissing(ctx, MarkUnreportedCsmsDisplayMessagesMissingParams{
			ChargeStationID: stationKey, ReportedRequestID: int32(requestId),
		}); err != nil {
			return fmt.Errorf("marking the display messages that %s does not report: %w", stationKey, err)
		}
		return nil
	})
}

// upsertStationReported stores the reported messages in the transaction of ctx: a
// message of the CSMS is marked reported, any other one is stored as reported.
func (s *Store) upsertStationReported(ctx context.Context, stationKey string, requestId int, reported []*store.DisplayMessage) error {
	q := s.writeQueries(ctx)
	for _, m := range reported {
		if err := q.MarkCsmsDisplayMessageReported(ctx, MarkCsmsDisplayMessageReportedParams{
			ReportedRequestID: pgtype.Int4{Int32: int32(requestId), Valid: true}, ChargeStationID: stationKey, MessageID: int32(m.Id),
		}); err != nil {
			return fmt.Errorf("marking display message %d of %s reported: %w", m.Id, stationKey, err)
		}
		c := displayMessageContent(m)
		c.ChargeStationID = stationKey
		c.ReportedRequestID = pgtype.Int4{Int32: int32(requestId), Valid: true}
		if err := q.UpsertStationDisplayMessage(ctx, c); err != nil {
			return fmt.Errorf("storing reported display message %d of %s: %w", m.Id, stationKey, err)
		}
	}
	return nil
}
