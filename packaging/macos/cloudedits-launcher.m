#import <Cocoa/Cocoa.h>
#include <libgen.h>
#include <mach-o/dyld.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

static NSString *resolveSiblingBinary(void) {
    uint32_t size = 0;
    _NSGetExecutablePath(NULL, &size);
    char *buf = (char *)malloc(size + 1);
    if (!buf) return nil;
    if (_NSGetExecutablePath(buf, &size) != 0) {
        free(buf);
        return nil;
    }
    buf[size] = '\0';
    NSString *exePath = [[NSString stringWithUTF8String:buf] stringByResolvingSymlinksInPath];
    free(buf);
    NSString *dir = [exePath stringByDeletingLastPathComponent];
    return [dir stringByAppendingPathComponent:@"cloudedits"];
}

static NSFileHandle *openLogFileHandle(void) {
    NSString *logDir = [NSHomeDirectory() stringByAppendingPathComponent:@"Library/Logs"];
    [[NSFileManager defaultManager] createDirectoryAtPath:logDir
                              withIntermediateDirectories:YES
                                               attributes:nil
                                                    error:nil];
    NSString *logPath = [logDir stringByAppendingPathComponent:@"cloudedits-gui.log"];
    if (![[NSFileManager defaultManager] fileExistsAtPath:logPath]) {
        [[NSFileManager defaultManager] createFileAtPath:logPath contents:nil attributes:nil];
    }
    NSFileHandle *fh = [NSFileHandle fileHandleForWritingAtPath:logPath];
    [fh seekToEndOfFile];
    return fh;
}

@interface CloudeditsAppDelegate : NSObject <NSApplicationDelegate>
@property (nonatomic, copy) NSString *binaryPath;
@property (nonatomic, strong) NSTask *guiTask;
@property (nonatomic, assign) BOOL terminating;
@end

@implementation CloudeditsAppDelegate

- (void)setupMainMenu {
    NSMenu *mainMenu = [[NSMenu alloc] init];
    NSMenuItem *appItem = [[NSMenuItem alloc] init];
    [mainMenu addItem:appItem];

    NSMenu *appMenu = [[NSMenu alloc] initWithTitle:@"cloudedits"];
    NSMenuItem *openItem = [[NSMenuItem alloc] initWithTitle:@"Open Setup in Browser"
                                                      action:@selector(openSetup:)
                                               keyEquivalent:@"o"];
    openItem.target = self;
    [appMenu addItem:openItem];
    [appMenu addItem:[NSMenuItem separatorItem]];
    NSMenuItem *quitItem = [[NSMenuItem alloc] initWithTitle:@"Quit cloudedits"
                                                      action:@selector(terminate:)
                                               keyEquivalent:@"q"];
    [appMenu addItem:quitItem];
    appItem.submenu = appMenu;
    [NSApp setMainMenu:mainMenu];
}

- (void)launchGUI {
    if (!self.binaryPath) return;
    NSTask *task = [[NSTask alloc] init];
    task.executableURL = [NSURL fileURLWithPath:self.binaryPath];
    task.arguments = @[ @"gui" ];
    NSFileHandle *logHandle = openLogFileHandle();
    if (logHandle) {
        task.standardOutput = logHandle;
        task.standardError = logHandle;
    }
    __weak typeof(self) weakSelf = self;
    task.terminationHandler = ^(NSTask * _Nonnull finishedTask) {
        (void)finishedTask;
        dispatch_async(dispatch_get_main_queue(), ^{
            __strong typeof(weakSelf) strongSelf = weakSelf;
            if (strongSelf && !strongSelf.terminating) {
                [NSApp terminate:nil];
            }
        });
    };
    NSError *err = nil;
    if ([task launchAndReturnError:&err]) {
        self.guiTask = task;
    } else {
        NSLog(@"cloudedits launcher failed to start gui: %@", err);
        [NSApp terminate:nil];
    }
}

- (void)openSetup:(id)sender {
    (void)sender;
    if (!self.binaryPath) return;
    // Running `cloudedits gui` while already running focuses/re-opens the existing loopback URL.
    NSTask *opener = [[NSTask alloc] init];
    opener.executableURL = [NSURL fileURLWithPath:self.binaryPath];
    opener.arguments = @[ @"gui" ];
    [opener launchAndReturnError:nil];
}

- (void)applicationDidFinishLaunching:(NSNotification *)notification {
    (void)notification;
    [self setupMainMenu];
    [self launchGUI];
}

- (BOOL)applicationShouldHandleReopen:(NSApplication *)sender hasVisibleWindows:(BOOL)flag {
    (void)sender;
    (void)flag;
    [self openSetup:nil];
    return YES;
}

- (void)applicationWillTerminate:(NSNotification *)notification {
    (void)notification;
    self.terminating = YES;
    if (self.guiTask && self.guiTask.isRunning) {
        [self.guiTask terminate];
    }
}

@end

int main(int argc, char *argv[]) {
    @autoreleasepool {
        NSString *binPath = resolveSiblingBinary();
        if (!binPath) {
            fprintf(stderr, "cloudedits-launcher: failed to locate cloudedits binary\n");
            return 1;
        }

        // CLI passthrough for any invocation other than Finder/Dock (0 args or -psn_*).
        if (argc > 1 && strncmp(argv[1], "-psn_", 5) != 0) {
            const char *cBin = [binPath fileSystemRepresentation];
            char **execArgs = (char **)calloc((size_t)argc + 1, sizeof(char *));
            if (!execArgs) return 1;
            execArgs[0] = (char *)cBin;
            for (int i = 1; i < argc; i++) {
                execArgs[i] = argv[i];
            }
            execv(cBin, execArgs);
            perror("execv cloudedits");
            free(execArgs);
            return 127;
        }

        NSApplication *app = [NSApplication sharedApplication];
        [app setActivationPolicy:NSApplicationActivationPolicyRegular];
        CloudeditsAppDelegate *delegate = [[CloudeditsAppDelegate alloc] init];
        delegate.binaryPath = binPath;
        app.delegate = delegate;
        [app run];
        return 0;
    }
}
