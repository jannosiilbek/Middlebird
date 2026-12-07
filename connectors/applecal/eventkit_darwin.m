// EventKit bridge for the Apple Calendar connector; the helpers it shares
// with Reminders' are in internal/ekit/ekit_bridge.h. The Reminders
// connector has its own bridge and store; both may hold access at once.

#import <CoreGraphics/CoreGraphics.h>

#include "ekit_bridge.h"
#include "eventkit_darwin.h"

extern void middlebirdCalendarChanged(void);

static EKEventStore *store;

char *middlebird_cal_status(void) { return authStatus(EKEntityTypeEvent); }

char *middlebird_cal_authorize(void) { return authorize(EKEntityTypeEvent, &store, middlebirdCalendarChanged); }

static NSString *str(NSDictionary *in, NSString *key) {
	id v = in[key];
	return [v isKindOfClass:[NSString class]] ? v : nil;
}

static NSString *day(NSDate *d) {
	NSCalendar *cal = [NSCalendar calendarWithIdentifier:NSCalendarIdentifierGregorian];
	cal.timeZone = [NSTimeZone localTimeZone];
	NSDateComponents *c = [cal components:NSCalendarUnitYear | NSCalendarUnitMonth | NSCalendarUnitDay fromDate:d];
	return [NSString stringWithFormat:@"%04ld-%02ld-%02ld", (long)c.year, (long)c.month, (long)c.day];
}

static NSDate *fromDay(NSString *s) {
	if (s.length != 10) return nil;
	NSCalendar *cal = [NSCalendar calendarWithIdentifier:NSCalendarIdentifierGregorian];
	cal.timeZone = [NSTimeZone localTimeZone];
	NSDateComponents *c = [[NSDateComponents alloc] init];
	c.year = [[s substringWithRange:NSMakeRange(0, 4)] integerValue];
	c.month = [[s substringWithRange:NSMakeRange(5, 2)] integerValue];
	c.day = [[s substringWithRange:NSMakeRange(8, 2)] integerValue];
	return [cal dateFromComponents:c];
}

static NSString *hexColor(CGColorRef c) {
	if (c == NULL) return @"";
	size_t n = CGColorGetNumberOfComponents(c);
	const CGFloat *v = CGColorGetComponents(c);
	if (v == NULL || n < 3) {
		if (v != NULL && n >= 1) return [NSString stringWithFormat:@"#%02x%02x%02x", (int)(v[0] * 255), (int)(v[0] * 255), (int)(v[0] * 255)];
		return @"";
	}
	return [NSString stringWithFormat:@"#%02x%02x%02x", (int)(v[0] * 255), (int)(v[1] * 255), (int)(v[2] * 255)];
}

static NSString *participantStatus(EKParticipantStatus st) {
	switch (st) {
	case EKParticipantStatusAccepted: return @"accepted";
	case EKParticipantStatusDeclined: return @"declined";
	case EKParticipantStatusTentative: return @"tentative";
	case EKParticipantStatusDelegated: return @"accepted";
	case EKParticipantStatusCompleted: return @"accepted";
	default: return @"needs_action";
	}
}

static NSDictionary *participantJSON(EKParticipant *p, BOOL organizer) {
	NSString *email = @"";
	NSString *u = p.URL.absoluteString ?: @"";
	if ([u.lowercaseString hasPrefix:@"mailto:"]) email = [[u substringFromIndex:7] stringByRemovingPercentEncoding] ?: @"";
	return @{@"email": email, @"name": p.name ?: @"", @"response": participantStatus(p.participantStatus),
			 @"organizer": @(organizer), @"self": @(p.isCurrentUser), @"optional": p.participantRole == EKParticipantRoleOptional ? @YES : @NO};
}

static NSString *weekday(EKRecurrenceDayOfWeek *d) {
	static NSArray *names;
	static dispatch_once_t once;
	dispatch_once(&once, ^{ names = @[@"SU", @"MO", @"TU", @"WE", @"TH", @"FR", @"SA"]; });
	NSString *n = names[(d.dayOfTheWeek - 1) % 7];
	return d.weekNumber != 0 ? [NSString stringWithFormat:@"%ld%@", (long)d.weekNumber, n] : n;
}

static NSString *joinNumbers(NSArray<NSNumber *> *ns) {
	NSMutableArray *out = [NSMutableArray array];
	for (NSNumber *n in ns) [out addObject:n.stringValue];
	return [out componentsJoinedByString:@","];
}

// rrule renders a rule as an iCalendar RRULE (without the prefix).
static NSString *rrule(EKRecurrenceRule *r) {
	NSArray *freqs = @[@"DAILY", @"WEEKLY", @"MONTHLY", @"YEARLY"];
	NSMutableArray *parts = [NSMutableArray arrayWithObject:[@"FREQ=" stringByAppendingString:freqs[r.frequency]]];
	if (r.interval > 1) [parts addObject:[NSString stringWithFormat:@"INTERVAL=%ld", (long)r.interval]];
	if (r.daysOfTheWeek.count) {
		NSMutableArray *ds = [NSMutableArray array];
		for (EKRecurrenceDayOfWeek *d in r.daysOfTheWeek) [ds addObject:weekday(d)];
		[parts addObject:[@"BYDAY=" stringByAppendingString:[ds componentsJoinedByString:@","]]];
	}
	if (r.daysOfTheMonth.count) [parts addObject:[@"BYMONTHDAY=" stringByAppendingString:joinNumbers(r.daysOfTheMonth)]];
	if (r.monthsOfTheYear.count) [parts addObject:[@"BYMONTH=" stringByAppendingString:joinNumbers(r.monthsOfTheYear)]];
	if (r.setPositions.count) [parts addObject:[@"BYSETPOS=" stringByAppendingString:joinNumbers(r.setPositions)]];
	if (r.recurrenceEnd.occurrenceCount > 0) {
		[parts addObject:[NSString stringWithFormat:@"COUNT=%lu", (unsigned long)r.recurrenceEnd.occurrenceCount]];
	} else if (r.recurrenceEnd.endDate) {
		NSDateFormatter *f = [[NSDateFormatter alloc] init];
		f.dateFormat = @"yyyyMMdd'T'HHmmss'Z'";
		f.timeZone = [NSTimeZone timeZoneWithAbbreviation:@"UTC"];
		f.locale = [NSLocale localeWithLocaleIdentifier:@"en_US_POSIX"];
		[parts addObject:[@"UNTIL=" stringByAppendingString:[f stringFromDate:r.recurrenceEnd.endDate]]];
	}
	return [parts componentsJoinedByString:@";"];
}

static NSArray<NSNumber *> *numbers(NSString *s) {
	NSMutableArray *out = [NSMutableArray array];
	for (NSString *p in [s componentsSeparatedByString:@","]) {
		if (p.length) [out addObject:@(p.integerValue)];
	}
	return out;
}

// parseRRule reads the subset of RRULE that EventKit can express.
static EKRecurrenceRule *parseRRule(NSString *s, NSString **problem) {
	NSMutableDictionary *kv = [NSMutableDictionary dictionary];
	for (NSString *p in [s componentsSeparatedByString:@";"]) {
		NSArray *a = [p componentsSeparatedByString:@"="];
		if (a.count == 2) kv[[a[0] uppercaseString]] = [a[1] uppercaseString];
	}
	NSDictionary *freqs = @{@"DAILY": @(EKRecurrenceFrequencyDaily), @"WEEKLY": @(EKRecurrenceFrequencyWeekly),
							@"MONTHLY": @(EKRecurrenceFrequencyMonthly), @"YEARLY": @(EKRecurrenceFrequencyYearly)};
	NSNumber *freq = freqs[kv[@"FREQ"] ?: @""];
	if (freq == nil) {
		*problem = @"recurrence needs FREQ=DAILY, WEEKLY, MONTHLY or YEARLY";
		return nil;
	}
	NSInteger interval = kv[@"INTERVAL"] ? [kv[@"INTERVAL"] integerValue] : 1;
	NSMutableArray *days = nil;
	if (kv[@"BYDAY"]) {
		days = [NSMutableArray array];
		NSArray *names = @[@"SU", @"MO", @"TU", @"WE", @"TH", @"FR", @"SA"];
		for (NSString *d in [kv[@"BYDAY"] componentsSeparatedByString:@","]) {
			if (d.length < 2) continue;
			NSString *name = [d substringFromIndex:d.length - 2];
			NSUInteger i = [names indexOfObject:name];
			if (i == NSNotFound) {
				*problem = [NSString stringWithFormat:@"recurrence BYDAY has an unknown day %@", d];
				return nil;
			}
			NSInteger week = [[d substringToIndex:d.length - 2] integerValue];
			[days addObject:[EKRecurrenceDayOfWeek dayOfWeek:(EKWeekday)(i + 1) weekNumber:week]];
		}
	}
	EKRecurrenceEnd *end = nil;
	if (kv[@"COUNT"]) {
		end = [EKRecurrenceEnd recurrenceEndWithOccurrenceCount:[kv[@"COUNT"] integerValue]];
	} else if (kv[@"UNTIL"]) {
		NSString *u = kv[@"UNTIL"];
		NSDateFormatter *f = [[NSDateFormatter alloc] init];
		f.locale = [NSLocale localeWithLocaleIdentifier:@"en_US_POSIX"];
		f.timeZone = [NSTimeZone timeZoneWithAbbreviation:@"UTC"];
		f.dateFormat = u.length > 8 ? @"yyyyMMdd'T'HHmmss'Z'" : @"yyyyMMdd";
		NSDate *d = [f dateFromString:u];
		if (d == nil) {
			*problem = @"recurrence UNTIL is not a date (20261231 or 20261231T000000Z)";
			return nil;
		}
		end = [EKRecurrenceEnd recurrenceEndWithEndDate:d];
	}
	return [[EKRecurrenceRule alloc] initRecurrenceWithFrequency:(EKRecurrenceFrequency)freq.integerValue
														interval:interval
												   daysOfTheWeek:days
												  daysOfTheMonth:kv[@"BYMONTHDAY"] ? numbers(kv[@"BYMONTHDAY"]) : nil
												 monthsOfTheYear:kv[@"BYMONTH"] ? numbers(kv[@"BYMONTH"]) : nil
												  weeksOfTheYear:nil
												   daysOfTheYear:nil
													setPositions:kv[@"BYSETPOS"] ? numbers(kv[@"BYSETPOS"]) : nil
															 end:end];
}

static NSDictionary *eventJSON(EKEvent *e) {
	NSMutableDictionary *m = [NSMutableDictionary dictionary];
	m[@"id"] = e.eventIdentifier ?: @"";
	m[@"calendar"] = e.calendar.calendarIdentifier ?: @"";
	m[@"title"] = e.title ?: @"";
	m[@"notes"] = e.notes ?: @"";
	m[@"location"] = e.location ?: @"";
	m[@"url"] = e.URL.absoluteString ?: @"";
	m[@"all_day"] = @(e.allDay);
	m[@"start"] = iso(e.startDate) ?: @"";
	m[@"end"] = iso(e.endDate) ?: @"";
	if (e.allDay) {
		m[@"start_date"] = day(e.startDate);
		m[@"end_date"] = day(e.endDate);
	}
	m[@"occurrence"] = iso(e.occurrenceDate) ?: @"";
	BOOL recurring = e.hasRecurrenceRules || e.isDetached;
	m[@"recurring"] = @(recurring);
	if (e.recurrenceRules.count) m[@"rrule"] = rrule(e.recurrenceRules.firstObject);
	switch (e.status) {
	case EKEventStatusCanceled: m[@"status"] = @"cancelled"; break;
	case EKEventStatusTentative: m[@"status"] = @"tentative"; break;
	default: m[@"status"] = @"confirmed";
	}
	m[@"free"] = e.availability == EKEventAvailabilityFree ? @YES : @NO;
	NSMutableArray *people = [NSMutableArray array];
	NSString *organizer = nil;
	if (e.organizer) {
		NSDictionary *o = participantJSON(e.organizer, YES);
		organizer = o[@"email"];
		[people addObject:o];
	}
	for (EKParticipant *p in e.attendees) {
		NSDictionary *a = participantJSON(p, NO);
		if (organizer.length && [a[@"email"] caseInsensitiveCompare:organizer] == NSOrderedSame) {
			// The organizer is often listed again as an attendee: keep one
			// entry with their answer.
			NSMutableDictionary *o = [people[0] mutableCopy];
			o[@"response"] = a[@"response"];
			people[0] = o;
			continue;
		}
		[people addObject:a];
	}
	m[@"attendees"] = people;
	if (e.creationDate) m[@"created_at"] = iso(e.creationDate);
	if (e.lastModifiedDate) m[@"updated_at"] = iso(e.lastModifiedDate);
	return m;
}

static NSDictionary *calendarJSON(EKCalendar *c, NSString *def) {
	return @{@"id": c.calendarIdentifier, @"title": c.title ?: @"", @"source": c.source.sourceIdentifier ?: @"",
			 @"color": hexColor(c.CGColor), @"default": @([c.calendarIdentifier isEqualToString:def]),
			 @"writable": @(c.allowsContentModifications), @"type": sourceType(c.type == EKCalendarTypeSubscription ? EKSourceTypeSubscribed : c.source.sourceType)};
}

char *middlebird_cal_snapshot(const char *in) {
	@autoreleasepool {
		if (store == nil) return fail(@"no access to Calendar");
		NSDictionary *req = parse(in);
		NSDate *from = fromISO(str(req, @"from")), *to = fromISO(str(req, @"to"));
		if (from == nil || to == nil) return fail(@"bad window");
		NSArray<EKCalendar *> *cals = [store calendarsForEntityType:EKEntityTypeEvent];
		NSString *def = [store defaultCalendarForNewEvents].calendarIdentifier ?: @"";
		NSMutableArray *calendars = [NSMutableArray array];
		NSMutableDictionary *sources = [NSMutableDictionary dictionary];
		for (EKCalendar *c in cals) {
			EKSource *s = c.source;
			NSString *sid = s.sourceIdentifier ?: @"";
			sources[sid] = @{@"id": sid, @"title": s.title ?: @"", @"type": sourceType(s.sourceType)};
			[calendars addObject:calendarJSON(c, def)];
		}
		// EventKit expands recurring events itself but only within spans of
		// at most four years, so ask a year at a time.
		NSMutableArray *events = [NSMutableArray array];
		NSMutableSet *seen = [NSMutableSet set];
		for (NSDate *a = from; [a compare:to] == NSOrderedAscending;) {
			NSDate *b = [a dateByAddingTimeInterval:365 * 24 * 3600];
			if ([b compare:to] == NSOrderedDescending) b = to;
			NSPredicate *p = [store predicateForEventsWithStartDate:a endDate:b calendars:nil];
			for (EKEvent *e in [store eventsMatchingPredicate:p]) {
				NSString *key = [NSString stringWithFormat:@"%@|%@", e.eventIdentifier, iso(e.occurrenceDate)];
				if ([seen containsObject:key]) continue;
				[seen addObject:key];
				[events addObject:eventJSON(e)];
			}
			a = b;
		}
		return json(@{@"sources": sources.allValues, @"calendars": calendars, @"events": events});
	}
}

// find returns the event, or the occurrence of a recurring event that
// started (originally) at occurrence.
static EKEvent *find(NSString *eid, NSString *occurrence) {
	NSDate *occ = fromISO(occurrence);
	if (occ == nil) return [store eventWithIdentifier:eid];
	NSPredicate *p = [store predicateForEventsWithStartDate:[occ dateByAddingTimeInterval:-2 * 24 * 3600]
													endDate:[occ dateByAddingTimeInterval:2 * 24 * 3600]
												  calendars:nil];
	for (EKEvent *e in [store eventsMatchingPredicate:p]) {
		if ([e.eventIdentifier isEqualToString:eid] && [e.occurrenceDate isEqualToDate:occ]) return e;
	}
	// Moved occurrences can be further away; fall back to the series.
	return nil;
}

// apply sets the fields present in in.
static NSString *apply(EKEvent *e, NSDictionary *in) {
	if (str(in, @"calendar")) {
		EKCalendar *c = [store calendarWithIdentifier:in[@"calendar"]];
		if (c == nil) return @"the calendar does not exist";
		if (!c.allowsContentModifications) return @"the calendar is read-only";
		e.calendar = c;
	}
	if (str(in, @"title")) e.title = in[@"title"];
	if (str(in, @"notes")) e.notes = [in[@"notes"] length] > 0 ? in[@"notes"] : nil;
	if (str(in, @"location")) e.location = [in[@"location"] length] > 0 ? in[@"location"] : nil;
	if (str(in, @"url")) e.URL = [in[@"url"] length] > 0 ? [NSURL URLWithString:in[@"url"]] : nil;
	if (in[@"free"]) e.availability = [in[@"free"] boolValue] ? EKEventAvailabilityFree : EKEventAvailabilityBusy;
	if (in[@"all_day"]) {
		BOOL allDay = [in[@"all_day"] boolValue];
		e.allDay = allDay;
		if (allDay) {
			NSDate *s = fromDay(str(in, @"start_date")), *last = fromDay(str(in, @"end_date"));
			if (s == nil || last == nil) return @"bad all-day dates";
			e.startDate = s;
			e.endDate = [last dateByAddingTimeInterval:24 * 3600 - 1];
		} else {
			NSDate *s = fromISO(str(in, @"start")), *f = fromISO(str(in, @"end"));
			if (s == nil || f == nil) return @"bad start or end";
			e.startDate = s;
			e.endDate = f;
		}
	} else if (in[@"shift"]) {
		// Moving a series: start and end move by their own amounts.
		NSTimeInterval ds = [in[@"shift"] doubleValue], de = in[@"shift_end"] ? [in[@"shift_end"] doubleValue] : ds;
		NSDate *s = [e.startDate dateByAddingTimeInterval:ds];
		e.endDate = [e.endDate dateByAddingTimeInterval:de];
		e.startDate = s;
	}
	if (str(in, @"rrule")) {
		for (EKRecurrenceRule *r in [e.recurrenceRules copy]) [e removeRecurrenceRule:r];
		if ([in[@"rrule"] length] > 0) {
			NSString *problem = nil;
			EKRecurrenceRule *r = parseRRule(in[@"rrule"], &problem);
			if (r == nil) return problem;
			[e addRecurrenceRule:r];
		}
	}
	return nil;
}

char *middlebird_cal_save(const char *in) {
	@autoreleasepool {
		if (store == nil) return fail(@"no access to Calendar");
		NSDictionary *req = parse(in);
		if (req == nil) return fail(@"bad request");
		EKEvent *e;
		NSString *eid = str(req, @"id");
		BOOL series = [str(req, @"span") isEqualToString:@"series"];
		if (eid.length > 0) {
			// A change to the whole series is made on its first occurrence.
			e = series ? [store eventWithIdentifier:eid] : find(eid, str(req, @"occurrence"));
			if (e == nil) return fail(@"the event no longer exists");
		} else {
			e = [EKEvent eventWithEventStore:store];
			e.timeZone = [NSTimeZone localTimeZone];
			if (!str(req, @"calendar")) e.calendar = [store defaultCalendarForNewEvents];
		}
		NSString *problem = apply(e, req);
		if (problem) return fail(problem);
		NSError *err = nil;
		if (![store saveEvent:e span:series ? EKSpanFutureEvents : EKSpanThisEvent commit:YES error:&err]) return fail(err.localizedDescription);
		return json(eventJSON(e));
	}
}

char *middlebird_cal_get(const char *in) {
	@autoreleasepool {
		if (store == nil) return fail(@"no access to Calendar");
		NSDictionary *req = parse(in);
		EKEvent *e = find(str(req, @"id"), str(req, @"occurrence"));
		if (e == nil) return fail(@"the event no longer exists");
		return json(eventJSON(e));
	}
}

char *middlebird_cal_delete(const char *in) {
	@autoreleasepool {
		if (store == nil) return fail(@"no access to Calendar");
		NSDictionary *req = parse(in);
		if (req == nil) return fail(@"bad request");
		BOOL series = [str(req, @"span") isEqualToString:@"series"];
		EKEvent *e = series ? [store eventWithIdentifier:str(req, @"id")] : find(str(req, @"id"), str(req, @"occurrence"));
		if (e == nil) return json(@{@"deleted": @YES});
		NSError *err = nil;
		if (![store removeEvent:e span:series ? EKSpanFutureEvents : EKSpanThisEvent commit:YES error:&err]) return fail(err.localizedDescription);
		return json(@{@"deleted": @YES});
	}
}
