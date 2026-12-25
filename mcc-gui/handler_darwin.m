#import <AppKit/AppKit.h>
#include "handler_darwin.h"

// Without ARC, like cgo's other C code: strings returned are the caller's.

char *mccLinkApp(void) {
	@autoreleasepool {
		NSURL *app = [[NSWorkspace sharedWorkspace] URLForApplicationToOpenURL:[NSURL URLWithString:@"mcrouter://x"]];
		return app.path ? strdup(app.path.UTF8String) : NULL;
	}
}

char *mccBundleID(const char *app) {
	@autoreleasepool {
		NSString *id = [NSBundle bundleWithPath:[NSString stringWithUTF8String:app]].bundleIdentifier;
		return id ? strdup(id.UTF8String) : NULL;
	}
}

char *mccTakeLinks(const char *app) {
	__block char *failed = NULL;
	dispatch_semaphore_t done = dispatch_semaphore_create(0);
	@autoreleasepool {
		NSURL *url = [NSURL fileURLWithPath:[NSString stringWithUTF8String:app]];
		dispatch_async(dispatch_get_main_queue(), ^{
			[[NSWorkspace sharedWorkspace] setDefaultApplicationAtURL:url
				toOpenURLsWithScheme:@"mcrouter"
				completionHandler:^(NSError *error) {
					if (error) {
						failed = strdup(error.localizedDescription.UTF8String);
					}
					dispatch_semaphore_signal(done);
				}];
		});
	}
	dispatch_semaphore_wait(done, DISPATCH_TIME_FOREVER);
	dispatch_release(done);
	return failed;
}
