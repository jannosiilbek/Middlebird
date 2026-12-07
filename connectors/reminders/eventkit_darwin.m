// EventKit bridge for the Reminders connector; the helpers it shares with
// Apple Calendar's are in internal/ekit/ekit_bridge.h.

#include "ekit_bridge.h"
#include "eventkit_darwin.h"

extern void middlebirdRemindersChanged(void);

static EKEventStore *store;

char *middlebird_rem_status(void) { return authStatus(EKEntityTypeReminder); }

char *middlebird_rem_authorize(void) { return authorize(EKEntityTypeReminder, &store, middlebirdRemindersChanged); }

static NSDictionary *reminderJSON(EKReminder *r) {
	NSMutableDictionary *m = [NSMutableDictionary dictionary];
	m[@"id"] = r.calendarItemIdentifier;
	m[@"list"] = r.calendar.calendarIdentifier ?: @"";
	m[@"title"] = r.title ?: @"";
	m[@"notes"] = r.notes ?: @"";
	m[@"url"] = r.URL.absoluteString ?: @"";
	m[@"priority"] = @(r.priority);
	m[@"completed"] = @(r.completed);
	if (r.completionDate) m[@"completed_at"] = iso(r.completionDate);
	if (r.creationDate) m[@"created_at"] = iso(r.creationDate);
	if (r.lastModifiedDate) m[@"updated_at"] = iso(r.lastModifiedDate);
	NSDateComponents *c = r.dueDateComponents;
	if (c != nil && c.year != NSDateComponentUndefined && c.month != NSDateComponentUndefined && c.day != NSDateComponentUndefined) {
		m[@"due_date"] = [NSString stringWithFormat:@"%04ld-%02ld-%02ld", (long)c.year, (long)c.month, (long)c.day];
		if (c.hour != NSDateComponentUndefined) {
			NSCalendar *cal = [NSCalendar calendarWithIdentifier:NSCalendarIdentifierGregorian];
			cal.timeZone = c.timeZone ?: [NSTimeZone localTimeZone];
			NSDate *d = [cal dateFromComponents:c];
			if (d) m[@"due_at"] = iso(d);
		}
	}
	return m;
}

char *middlebird_rem_snapshot(void) {
	@autoreleasepool {
		if (store == nil) return fail(@"no access to Reminders");
		NSArray<EKCalendar *> *cals = [store calendarsForEntityType:EKEntityTypeReminder];
		EKCalendar *def = [store defaultCalendarForNewReminders];
		NSMutableArray *lists = [NSMutableArray array];
		NSMutableDictionary *sources = [NSMutableDictionary dictionary];
		for (EKCalendar *c in cals) {
			EKSource *s = c.source;
			NSString *sid = s.sourceIdentifier ?: @"";
			sources[sid] = @{@"id": sid, @"title": s.title ?: @"", @"type": sourceType(s.sourceType)};
			[lists addObject:@{@"id": c.calendarIdentifier, @"title": c.title ?: @"", @"source": sid,
							   @"default": @([c.calendarIdentifier isEqualToString:def.calendarIdentifier]),
							   @"writable": @(c.allowsContentModifications)}];
		}
		__block NSArray<EKReminder *> *found = nil;
		dispatch_semaphore_t sem = dispatch_semaphore_create(0);
		[store fetchRemindersMatchingPredicate:[store predicateForRemindersInCalendars:nil]
									completion:^(NSArray<EKReminder *> *rs) {
										found = rs;
										dispatch_semaphore_signal(sem);
									}];
		if (dispatch_semaphore_wait(sem, dispatch_time(DISPATCH_TIME_NOW, 120 * NSEC_PER_SEC)) != 0) {
			return fail(@"Reminders did not answer within 2 minutes");
		}
		NSMutableArray *items = [NSMutableArray arrayWithCapacity:found.count];
		for (EKReminder *r in found) [items addObject:reminderJSON(r)];
		return json(@{@"sources": sources.allValues, @"lists": lists, @"reminders": items});
	}
}

static NSDateComponents *dueComponents(NSDictionary *in) {
	NSString *at = in[@"due_at"], *date = in[@"due_date"];
	NSCalendar *cal = [NSCalendar calendarWithIdentifier:NSCalendarIdentifierGregorian];
	cal.timeZone = [NSTimeZone localTimeZone];
	if ([at isKindOfClass:[NSString class]] && at.length > 0) {
		NSDate *d = fromISO(at);
		if (d == nil) return nil;
		NSDateComponents *c = [cal components:NSCalendarUnitYear | NSCalendarUnitMonth | NSCalendarUnitDay | NSCalendarUnitHour | NSCalendarUnitMinute fromDate:d];
		c.timeZone = cal.timeZone;
		return c;
	}
	if ([date isKindOfClass:[NSString class]] && date.length == 10) {
		NSDateComponents *c = [[NSDateComponents alloc] init];
		c.year = [[date substringWithRange:NSMakeRange(0, 4)] integerValue];
		c.month = [[date substringWithRange:NSMakeRange(5, 2)] integerValue];
		c.day = [[date substringWithRange:NSMakeRange(8, 2)] integerValue];
		return c;
	}
	return nil;
}

// apply sets the fields present in in. Due dates with a time get an alarm
// at that time, as Reminders.app does; others lose Middlebird-relevant alarms.
static NSString *apply(EKReminder *r, NSDictionary *in) {
	if (in[@"list"]) {
		EKCalendar *c = [store calendarWithIdentifier:in[@"list"]];
		if (c == nil) return @"the list does not exist";
		if (!c.allowsContentModifications) return @"the list is read-only";
		r.calendar = c;
	}
	if (in[@"title"]) r.title = in[@"title"];
	if (in[@"notes"]) r.notes = [in[@"notes"] length] > 0 ? in[@"notes"] : nil;
	if (in[@"url"]) r.URL = [in[@"url"] length] > 0 ? [NSURL URLWithString:in[@"url"]] : nil;
	if (in[@"priority"]) r.priority = [in[@"priority"] integerValue];
	if (in[@"due"]) {
		NSDictionary *due = in[@"due"];
		NSDateComponents *c = dueComponents(due);
		r.dueDateComponents = c;
		for (EKAlarm *a in [r.alarms copy]) {
			if (a.absoluteDate != nil) [r removeAlarm:a];
		}
		if (c != nil && c.hour != NSDateComponentUndefined) {
			NSDate *d = fromISO(due[@"due_at"]);
			if (d) [r addAlarm:[EKAlarm alarmWithAbsoluteDate:d]];
		}
	}
	if (in[@"completed"]) r.completed = [in[@"completed"] boolValue];
	return nil;
}

char *middlebird_rem_save(const char *in) {
	@autoreleasepool {
		if (store == nil) return fail(@"no access to Reminders");
		NSDictionary *req = parse(in);
		if (req == nil) return fail(@"bad request");
		EKReminder *r;
		NSString *rid = req[@"id"];
		if (rid.length > 0) {
			EKCalendarItem *it = [store calendarItemWithIdentifier:rid];
			if (![it isKindOfClass:[EKReminder class]]) return fail(@"the reminder no longer exists");
			r = (EKReminder *)it;
		} else {
			r = [EKReminder reminderWithEventStore:store];
			if (!req[@"list"]) r.calendar = [store defaultCalendarForNewReminders];
		}
		NSString *problem = apply(r, req);
		if (problem) return fail(problem);
		NSError *err = nil;
		if (![store saveReminder:r commit:YES error:&err]) return fail(err.localizedDescription);
		return json(reminderJSON(r));
	}
}

char *middlebird_rem_delete(const char *in) {
	@autoreleasepool {
		if (store == nil) return fail(@"no access to Reminders");
		NSDictionary *req = parse(in);
		NSString *rid = req[@"id"];
		if (![rid isKindOfClass:[NSString class]]) return fail(@"bad request");
		EKCalendarItem *it = [store calendarItemWithIdentifier:rid];
		if (it == nil) return json(@{@"deleted": @YES});
		if (![it isKindOfClass:[EKReminder class]]) return fail(@"not a reminder");
		NSError *err = nil;
		if (![store removeReminder:(EKReminder *)it commit:YES error:&err]) return fail(err.localizedDescription);
		return json(@{@"deleted": @YES});
	}
}
