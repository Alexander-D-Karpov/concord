package calendar

import (
	"context"

	calendarv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/calendar/v1"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
)

// Handler is the CalendarService gRPC server, a thin translation layer over the
// calendar Service. It checks that required ids are present and maps proto to
// domain; every authorization decision lives in the service, so a new RPC cannot
// accidentally be added without one.
type Handler struct {
	calendarv1.UnimplementedCalendarServiceServer
	service *Service
}

// NewHandler constructs the CalendarService handler.
func NewHandler(service *Service) *Handler {
	return &Handler{service: service}
}

// Handler implements the full generated service interface. The assertion is here
// rather than left to the registration call site so a proto change that adds an
// RPC breaks this package's build, not the composition root's.
var _ calendarv1.CalendarServiceServer = (*Handler)(nil)

// CreateEvent handles the CreateEvent RPC.
func (h *Handler) CreateEvent(ctx context.Context, req *calendarv1.CreateEventRequest) (*calendarv1.CalendarEvent, error) {
	if req.GetGuildId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id is required"))
	}
	if req.GetStartsAt() == nil || req.GetEndsAt() == nil {
		return nil, errors.ToGRPCError(errors.BadRequest("starts_at and ends_at are required"))
	}

	channelID, err := optionalUUID(req.GetChannelId(), "channel_id")
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	event, err := h.service.CreateEvent(ctx, req.GetGuildId(), CreateEventParams{
		Title:           req.GetTitle(),
		Description:     req.GetDescription(),
		StartsAt:        req.GetStartsAt().AsTime(),
		EndsAt:          req.GetEndsAt().AsTime(),
		Timezone:        req.GetTimezone(),
		Location:        req.GetLocation(),
		ChannelID:       channelID,
		Recurrence:      fromProtoRecurrence(req.GetRecurrence()),
		ReminderMinutes: req.GetReminderMinutesBefore(),
	})
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoEvent(event), nil
}

// GetEvent handles the GetEvent RPC.
func (h *Handler) GetEvent(ctx context.Context, req *calendarv1.GetEventRequest) (*calendarv1.CalendarEvent, error) {
	if req.GetGuildId() == "" || req.GetEventId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id and event_id are required"))
	}

	event, err := h.service.GetEvent(ctx, req.GetGuildId(), req.GetEventId())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoEvent(event), nil
}

// UpdateEvent handles the UpdateEvent RPC. Optional wrappers become pointers, so
// an absent field is left unchanged and a present-but-empty one clears the value;
// see stringWrapper.
func (h *Handler) UpdateEvent(ctx context.Context, req *calendarv1.UpdateEventRequest) (*calendarv1.CalendarEvent, error) {
	if req.GetGuildId() == "" || req.GetEventId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id and event_id are required"))
	}

	params := UpdateEventParams{
		Title:            stringWrapper(req.GetTitle()),
		Description:      stringWrapper(req.GetDescription()),
		StartsAt:         timePointer(req.GetStartsAt()),
		EndsAt:           timePointer(req.GetEndsAt()),
		Timezone:         stringWrapper(req.GetTimezone()),
		Location:         stringWrapper(req.GetLocation()),
		ChannelID:        stringWrapper(req.GetChannelId()),
		ClearRecurrence:  req.GetClearRecurrence(),
		ReminderMinutes:  req.GetReminderMinutesBefore(),
		ReplaceReminders: req.GetReplaceReminders(),
	}
	if r := req.GetRecurrence(); r != nil {
		rule := fromProtoRecurrence(r)
		params.Recurrence = &rule
	}

	event, err := h.service.UpdateEvent(ctx, req.GetGuildId(), req.GetEventId(), params)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoEvent(event), nil
}

// DeleteEvent handles the DeleteEvent RPC.
func (h *Handler) DeleteEvent(ctx context.Context, req *calendarv1.DeleteEventRequest) (*calendarv1.EmptyResponse, error) {
	if req.GetGuildId() == "" || req.GetEventId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id and event_id are required"))
	}
	if err := h.service.DeleteEvent(ctx, req.GetGuildId(), req.GetEventId()); err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &calendarv1.EmptyResponse{}, nil
}

// ListEvents handles the ListEvents RPC. Both window bounds are optional on the
// wire; the service supplies and clamps the defaults.
func (h *Handler) ListEvents(ctx context.Context, req *calendarv1.ListEventsRequest) (*calendarv1.ListEventsResponse, error) {
	if req.GetGuildId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id is required"))
	}

	result, err := h.service.ListEvents(
		ctx,
		req.GetGuildId(),
		timePointer(req.GetWindowStart()),
		timePointer(req.GetWindowEnd()),
		req.GetChannelId(),
	)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	resp := &calendarv1.ListEventsResponse{
		Events:      make([]*calendarv1.CalendarEvent, 0, len(result.Events)),
		Occurrences: make([]*calendarv1.EventOccurrence, 0, len(result.Occurrences)),
		Truncated:   result.Truncated,
	}
	for _, e := range result.Events {
		resp.Events = append(resp.Events, toProtoEvent(e))
	}
	for i := range result.Occurrences {
		resp.Occurrences = append(resp.Occurrences, toProtoOccurrence(&result.Occurrences[i]))
	}
	return resp, nil
}

// SetRsvp handles the SetRsvp RPC. An UNSPECIFIED status withdraws the caller's
// answer rather than being rejected, which is how a client spells "never mind".
func (h *Handler) SetRsvp(ctx context.Context, req *calendarv1.SetRsvpRequest) (*calendarv1.CalendarEvent, error) {
	if req.GetGuildId() == "" || req.GetEventId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id and event_id are required"))
	}

	event, err := h.service.SetRSVP(ctx, req.GetGuildId(), req.GetEventId(), fromProtoRSVPStatus(req.GetStatus()))
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoEvent(event), nil
}

// ListRsvps handles the ListRsvps RPC.
func (h *Handler) ListRsvps(ctx context.Context, req *calendarv1.ListRsvpsRequest) (*calendarv1.ListRsvpsResponse, error) {
	if req.GetGuildId() == "" || req.GetEventId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id and event_id are required"))
	}

	list, counts, err := h.service.ListRSVPs(ctx, req.GetGuildId(), req.GetEventId(), fromProtoRSVPStatus(req.GetStatus()))
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	resp := &calendarv1.ListRsvpsResponse{
		Rsvps:  make([]*calendarv1.Rsvp, 0, len(list)),
		Counts: toProtoRSVPCounts(counts),
	}
	for _, v := range list {
		resp.Rsvps = append(resp.Rsvps, toProtoRSVP(v))
	}
	return resp, nil
}

// UpdateOccurrence handles the UpdateOccurrence RPC.
func (h *Handler) UpdateOccurrence(ctx context.Context, req *calendarv1.UpdateOccurrenceRequest) (*calendarv1.EventOccurrence, error) {
	if req.GetGuildId() == "" || req.GetEventId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id and event_id are required"))
	}
	if req.GetOccurrenceId() == 0 {
		return nil, errors.ToGRPCError(errors.BadRequest("occurrence_id is required"))
	}

	occ, err := h.service.UpdateOccurrence(ctx, req.GetGuildId(), req.GetEventId(), req.GetOccurrenceId(),
		UpdateOccurrenceParams{
			StartsAt:    timePointer(req.GetStartsAt()),
			EndsAt:      timePointer(req.GetEndsAt()),
			Title:       stringWrapper(req.GetTitle()),
			Description: stringWrapper(req.GetDescription()),
			Location:    stringWrapper(req.GetLocation()),
			ChannelID:   stringWrapper(req.GetChannelId()),
		})
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoOccurrence(occ), nil
}

// CancelOccurrence handles the CancelOccurrence RPC.
func (h *Handler) CancelOccurrence(ctx context.Context, req *calendarv1.CancelOccurrenceRequest) (*calendarv1.EmptyResponse, error) {
	if req.GetGuildId() == "" || req.GetEventId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id and event_id are required"))
	}
	if req.GetOccurrenceId() == 0 {
		return nil, errors.ToGRPCError(errors.BadRequest("occurrence_id is required"))
	}

	if err := h.service.CancelOccurrence(ctx, req.GetGuildId(), req.GetEventId(), req.GetOccurrenceId()); err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &calendarv1.EmptyResponse{}, nil
}

// RestoreOccurrence handles the RestoreOccurrence RPC.
func (h *Handler) RestoreOccurrence(ctx context.Context, req *calendarv1.RestoreOccurrenceRequest) (*calendarv1.EmptyResponse, error) {
	if req.GetGuildId() == "" || req.GetEventId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id and event_id are required"))
	}
	if req.GetOccurrenceId() == 0 {
		return nil, errors.ToGRPCError(errors.BadRequest("occurrence_id is required"))
	}

	if err := h.service.RestoreOccurrence(ctx, req.GetGuildId(), req.GetEventId(), req.GetOccurrenceId()); err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &calendarv1.EmptyResponse{}, nil
}
