// What the EventKit bridges of the Reminders and Apple Calendar connectors
// share on the Objective-C side: JSON in and out, authorization names,
// account types, ISO 8601 times, and asking for access and following
// changes. Every bridge call takes and returns JSON as a malloc'd C string
// (the Go side frees it); errors come back as {"error": "..."}.
//
// Include it from a connector's eventkit_darwin.m, with
// `#cgo CFLAGS: -I${SRCDIR}/../../internal/ekit`.

#pragma once

#import <EventKit/EventKit.h>
#import <Foundation/Foundation.h>

static inline char *json(id obj) {
	NSError *err = nil;
	NSData *d = [NSJSONSerialization dataWithJSONObject:obj options:0 error:&err];
	if (d == nil) {
		d = [NSJSONSerialization dataWithJSONObject:@{@"error": err.localizedDescription ?: @"encoding failed"} options:0 error:nil];
	}
	NSString *s = [[NSString alloc] initWithData:d encoding:NSUTF8StringEncoding];
	return strdup(s.UTF8String);
}

static inline char *fail(NSString *msg) { return json(@{@"error": msg ?: @"unknown error"}); }

static inline NSDictionary *parse(const char *in) {
	NSData *d = [NSData dataWithBytes:in length:strlen(in)];
	id obj = [NSJSONSerialization JSONObjectWithData:d options:0 error:nil];
	return [obj isKindOfClass:[NSDictionary class]] ? obj : nil;
}

static inline NSString *statusName(EKAuthorizationStatus st) {
	switch (st) {
	case EKAuthorizationStatusNotDetermined: return @"not_determined";
	case EKAuthorizationStatusRestricted: return @"restricted";
	case EKAuthorizationStatusDenied: return @"denied";
	case EKAuthorizationStatusFullAccess: return @"full_access";
	case EKAuthorizationStatusWriteOnly: return @"write_only";
	}
	return @"unknown";
}

static inline NSString *sourceType(EKSourceType t) {
	switch (t) {
	case EKSourceTypeLocal: return @"local";
	case EKSourceTypeExchange: return @"exchange";
	case EKSourceTypeCalDAV: return @"caldav";
	case EKSourceTypeMobileMe: return @"mobileme";
	case EKSourceTypeSubscribed: return @"subscribed";
	case EKSourceTypeBirthdays: return @"birthdays";
	}
	return @"other";
}

static inline NSISO8601DateFormatter *isoFormatter(void) {
	static NSISO8601DateFormatter *f;
	static dispatch_once_t once;
	dispatch_once(&once, ^{ f = [[NSISO8601DateFormatter alloc] init]; });
	return f;
}

static inline NSString *iso(NSDate *d) { return d ? [isoFormatter() stringFromDate:d] : nil; }

static inline NSDate *fromISO(NSString *s) { return s.length ? [isoFormatter() dateFromString:s] : nil; }

// authStatus reports the authorization status for type without asking.
static inline char *authStatus(EKEntityType type) {
	return json(@{@"status": statusName([EKEventStore authorizationStatusForEntityType:type])});
}

// authorize asks the user for full access to type if they were not asked
// yet (waiting up to 10 minutes for the answer) and, once access is
// granted, opens *store and calls changed on every change notification.
static inline char *authorize(EKEntityType type, EKEventStore *__strong *store, void (*changed)(void)) {
	@autoreleasepool {
		EKAuthorizationStatus st = [EKEventStore authorizationStatusForEntityType:type];
		if (st == EKAuthorizationStatusNotDetermined) {
			EKEventStore *s = [[EKEventStore alloc] init];
			dispatch_semaphore_t sem = dispatch_semaphore_create(0);
			void (^answered)(BOOL, NSError *) = ^(BOOL granted, NSError *error) {
				dispatch_semaphore_signal(sem);
			};
			if (type == EKEntityTypeReminder) {
				[s requestFullAccessToRemindersWithCompletion:answered];
			} else {
				[s requestFullAccessToEventsWithCompletion:answered];
			}
			dispatch_semaphore_wait(sem, dispatch_time(DISPATCH_TIME_NOW, 600 * NSEC_PER_SEC));
			st = [EKEventStore authorizationStatusForEntityType:type];
		}
		if (st == EKAuthorizationStatusFullAccess && *store == nil) {
			*store = [[EKEventStore alloc] init];
			[[NSNotificationCenter defaultCenter] addObserverForName:EKEventStoreChangedNotification
															  object:*store
															   queue:[[NSOperationQueue alloc] init]
														  usingBlock:^(NSNotification *n) { changed(); }];
		}
		return json(@{@"status": statusName(st)});
	}
}
