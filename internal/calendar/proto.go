package calendar

import (
	"time"

	calendarv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/calendar/v1"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// This file is the only place domain types and wire types meet. Keeping the
// mapping here (rather than inline in the handler) means the reminder worker,
// which also emits proto payloads but never sees a gRPC request, uses exactly the
// same conversions as a request path does.

// toProtoEvent renders a series for the wire. A nil event maps to nil rather than
// to an empty message, so an absent field stays absent.
func toProtoEvent(e *Event) *calendarv1.CalendarEvent {
	if e == nil {
		return nil
	}
	out := &calendarv1.CalendarEvent{
		Id:                    e.ID.String(),
		GuildId:               e.GuildID.String(),
		Title:                 e.Title,
		Description:           e.Description,
		StartsAt:              timestamppb.New(e.StartsAt),
		EndsAt:                timestamppb.New(e.EndsAt),
		Timezone:              e.Timezone,
		Location:              e.Location,
		CreatorId:             e.CreatorID.String(),
		ReminderMinutesBefore: e.ReminderMinutes,
		RsvpCounts:            toProtoRSVPCounts(e.RSVPCounts),
		MyRsvp:                toProtoRSVPStatus(e.MyRSVP),
		CreatedAt:             timestamppb.New(e.CreatedAt),
		UpdatedAt:             timestamppb.New(e.UpdatedAt),
	}
	if e.ChannelID != nil {
		out.ChannelId = e.ChannelID.String()
	}
	if e.Recurrence.Recurs() {
		out.Recurrence = toProtoRecurrence(e.Recurrence)
	}
	return out
}

// toProtoRecurrence renders a recurrence rule. A non-recurring rule is not
// rendered at all (see toProtoEvent), so this always describes a real series.
func toProtoRecurrence(r RecurrenceRule) *calendarv1.RecurrenceRule {
	out := &calendarv1.RecurrenceRule{
		Frequency: toProtoFrequency(r.Frequency),
		Interval:  int32(r.EffectiveInterval()),
		Count:     int32(r.Count),
	}
	if r.Until != nil {
		out.Until = timestamppb.New(*r.Until)
	}
	return out
}

// toProtoFrequency maps a stored frequency onto its enum value.
func toProtoFrequency(f Frequency) calendarv1.RecurrenceFrequency {
	switch f {
	case FreqDaily:
		return calendarv1.RecurrenceFrequency_RECURRENCE_FREQUENCY_DAILY
	case FreqWeekly:
		return calendarv1.RecurrenceFrequency_RECURRENCE_FREQUENCY_WEEKLY
	case FreqMonthly:
		return calendarv1.RecurrenceFrequency_RECURRENCE_FREQUENCY_MONTHLY
	default:
		return calendarv1.RecurrenceFrequency_RECURRENCE_FREQUENCY_UNSPECIFIED
	}
}

// fromProtoRecurrence maps a wire rule onto the domain. A nil rule and an
// UNSPECIFIED frequency both mean "does not recur", which lets a client clear a
// recurrence by omitting the field.
//
// It does not validate; validateRecurrence does, on the merged row, so create and
// update cannot drift.
func fromProtoRecurrence(r *calendarv1.RecurrenceRule) RecurrenceRule {
	if r == nil {
		return RecurrenceRule{}
	}
	out := RecurrenceRule{
		Frequency: fromProtoFrequency(r.GetFrequency()),
		Interval:  int(r.GetInterval()),
		Count:     int(r.GetCount()),
	}
	if u := r.GetUntil(); u != nil {
		t := u.AsTime().UTC()
		out.Until = &t
	}
	return out
}

// fromProtoFrequency maps an enum value onto a stored frequency. An unrecognized
// value becomes FreqNone, which validateRecurrence then treats as a one-off
// rather than rejecting — a client from a future version asking for a frequency
// this build cannot expand gets a single event, not an error.
func fromProtoFrequency(f calendarv1.RecurrenceFrequency) Frequency {
	switch f {
	case calendarv1.RecurrenceFrequency_RECURRENCE_FREQUENCY_DAILY:
		return FreqDaily
	case calendarv1.RecurrenceFrequency_RECURRENCE_FREQUENCY_WEEKLY:
		return FreqWeekly
	case calendarv1.RecurrenceFrequency_RECURRENCE_FREQUENCY_MONTHLY:
		return FreqMonthly
	default:
		return FreqNone
	}
}

// toProtoOccurrence renders one expanded occurrence.
func toProtoOccurrence(o *Occurrence) *calendarv1.EventOccurrence {
	if o == nil {
		return nil
	}
	out := &calendarv1.EventOccurrence{
		EventId:       o.EventID.String(),
		OccurrenceId:  occurrenceKey(o.OccurrenceStart),
		StartsAt:      timestamppb.New(o.StartsAt),
		EndsAt:        timestamppb.New(o.EndsAt),
		LocalStartsAt: o.LocalStartsAt,
		Timezone:      o.Timezone,
		Title:         o.Title,
		Description:   o.Description,
		Location:      o.Location,
		Overridden:    o.Overridden,
	}
	if o.ChannelID != nil {
		out.ChannelId = o.ChannelID.String()
	}
	return out
}

// toProtoRSVPStatus maps an answer onto its enum value. RSVPNone renders as
// UNSPECIFIED, which is how "has not answered" reaches a client.
func toProtoRSVPStatus(s RSVPStatus) calendarv1.RsvpStatus {
	switch s {
	case RSVPGoing:
		return calendarv1.RsvpStatus_RSVP_STATUS_GOING
	case RSVPMaybe:
		return calendarv1.RsvpStatus_RSVP_STATUS_MAYBE
	case RSVPNotGoing:
		return calendarv1.RsvpStatus_RSVP_STATUS_NOT_GOING
	default:
		return calendarv1.RsvpStatus_RSVP_STATUS_UNSPECIFIED
	}
}

// fromProtoRSVPStatus maps an enum value onto an answer. UNSPECIFIED becomes
// RSVPNone, which SetRSVP reads as "withdraw my answer".
func fromProtoRSVPStatus(s calendarv1.RsvpStatus) RSVPStatus {
	switch s {
	case calendarv1.RsvpStatus_RSVP_STATUS_GOING:
		return RSVPGoing
	case calendarv1.RsvpStatus_RSVP_STATUS_MAYBE:
		return RSVPMaybe
	case calendarv1.RsvpStatus_RSVP_STATUS_NOT_GOING:
		return RSVPNotGoing
	default:
		return RSVPNone
	}
}

// toProtoRSVPCounts renders an event's tally.
func toProtoRSVPCounts(c RSVPCounts) *calendarv1.RsvpCounts {
	return &calendarv1.RsvpCounts{
		Going:    int32(c.Going),
		Maybe:    int32(c.Maybe),
		NotGoing: int32(c.NotGoing),
	}
}

// toProtoRSVP renders one member's answer.
func toProtoRSVP(v RSVP) *calendarv1.Rsvp {
	return &calendarv1.Rsvp{
		EventId:   v.EventID.String(),
		UserId:    v.UserID.String(),
		Status:    toProtoRSVPStatus(v.Status),
		UpdatedAt: timestamppb.New(v.UpdatedAt),
	}
}

// stringWrapper unwraps an optional StringValue into a pointer, preserving the
// difference between "absent" (nil) and "present but empty" (pointer to ""),
// which the service reads as a request to clear the field. That distinction is
// the whole reason these request fields are wrappers and not bare strings.
func stringWrapper(w *wrapperspb.StringValue) *string {
	if w == nil {
		return nil
	}
	v := w.GetValue()
	return &v
}

// timePointer converts an optional Timestamp into an optional UTC time, so an
// omitted timestamp stays omitted instead of becoming the zero instant.
func timePointer(ts *timestamppb.Timestamp) *time.Time {
	if ts == nil {
		return nil
	}
	t := ts.AsTime().UTC()
	return &t
}

// optionalUUID parses an id that may be absent, returning nil for the empty
// string. Used for the channel pointer, where "" means the event has no channel.
func optionalUUID(raw, field string) (*uuid.UUID, error) {
	if raw == "" {
		return nil, nil
	}
	id, err := parseID(raw, field)
	if err != nil {
		return nil, err
	}
	return &id, nil
}
