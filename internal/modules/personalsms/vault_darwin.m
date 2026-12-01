#import <AppKit/AppKit.h>
#import <LocalAuthentication/LocalAuthentication.h>
#import <Security/Security.h>
#include <stdlib.h>
#include <string.h>

static NSMutableDictionary *entry(NSString *account) {
    return [NSMutableDictionary dictionaryWithDictionary:@{
        (__bridge id)kSecClass:(__bridge id)kSecClassGenericPassword,
        (__bridge id)kSecAttrService:@"ai.yijie.feat178.sms-operator",
        (__bridge id)kSecAttrAccount:account
    }];
}
// This dedicated executable uses the ordinary macOS login keychain, as the
// image provider does. Only an attended operator command may request access.
static BOOL attended = NO;
int yj178_interaction(int allow) {
#pragma clang diagnostic push
#pragma clang diagnostic ignored "-Wdeprecated-declarations"
    OSStatus status = SecKeychainSetUserInteractionAllowed(allow != 0);
#pragma clang diagnostic pop
    if (status == errSecSuccess) attended = allow != 0;
    return status;
}
static OSStatus readEntry(NSString *account, CFTypeRef *value) {
    LAContext *context = [[[LAContext alloc] init] autorelease];
    context.interactionNotAllowed = !attended;
    NSMutableDictionary *query = entry(account);
    query[(id)kSecUseAuthenticationContext] = context;
    query[(id)kSecReturnData] = @YES;
    query[(id)kSecMatchLimit] = (id)kSecMatchLimitOne;
    return SecItemCopyMatching((CFDictionaryRef)query, value);
}
static int copyBytes(NSData *data, unsigned char **out, size_t *length) {
    if (!data || data.length == 0 || data.length > 16384) return errSecParam;
    *out = malloc(data.length);
    if (!*out) return errSecAllocate;
    memcpy(*out,data.bytes,data.length); *length=data.length; return 0;
}
void yj178_release(void *p, size_t n) { if (p) { memset_s(p,n,0,n); free(p); } }
int yj178_probe(void) { @autoreleasepool {
    NSMutableDictionary *key=entry([@"probe-" stringByAppendingString:NSUUID.UUID.UUIDString]);
    NSMutableDictionary *item=[NSMutableDictionary dictionaryWithDictionary:key];
    NSData *nonce=[NSUUID.UUID.UUIDString dataUsingEncoding:NSUTF8StringEncoding];
    item[(__bridge id)kSecValueData]=nonce;
    OSStatus status=SecItemAdd((__bridge CFDictionaryRef)item,NULL);
    if (status!=errSecSuccess) return status;
    CFTypeRef found=NULL;
    status=readEntry(key[(id)kSecAttrAccount],&found);
    BOOL equal=found && [nonce isEqual:(__bridge NSData *)found]; if(found) CFRelease(found);
    OSStatus deleted=SecItemDelete((__bridge CFDictionaryRef)key);
    return status!=0 ? status : deleted!=0 ? deleted : equal ? 0 : errSecDecode;
} }
int yj178_read(unsigned char **out,size_t *n) { @autoreleasepool {
    CFTypeRef result=NULL;
    OSStatus status=readEntry(@"configuration-v1",&result);
    if(status!=errSecSuccess)return status;
    int code=result && CFGetTypeID(result)==CFDataGetTypeID()
        ? copyBytes((__bridge NSData *)result,out,n) : errSecDecode;
    if(result)CFRelease(result);
    return code;
} }
int yj178_save(void *p,size_t n) { @autoreleasepool {
    NSMutableDictionary *key=entry(@"configuration-v1");
    NSData *data=[NSData dataWithBytes:p length:n];
    NSDictionary *update=@{(__bridge id)kSecValueData:data};
    OSStatus status=SecItemUpdate((__bridge CFDictionaryRef)key,(__bridge CFDictionaryRef)update);
    if(status!=errSecItemNotFound)return status;
    key[(__bridge id)kSecValueData]=data;
    return SecItemAdd((__bridge CFDictionaryRef)key,NULL);
} }
int yj178_form(const char *routing,int openRegistration,unsigned char **out,size_t *n) { @autoreleasepool {
    if (![NSThread isMainThread]) return errSecParam;
    NSApplication *app=[NSApplication sharedApplication];
    [app setActivationPolicy:NSApplicationActivationPolicyAccessory]; [app activateIgnoringOtherApps:YES];
    NSAlert *alert=[[[NSAlert alloc] init] autorelease]; alert.messageText=@"配置易界本地短信验证";
    alert.informativeText=@"凭据保存在此 Mac 登录钥匙串的易界短信专属条目中，以后启动时自动读取。保存配置不发短信。实际发码仅限下列两个授权号码。";
    NSDictionary *defaults=nil;
    if (routing) {
        NSData *data=[[NSString stringWithUTF8String:routing] dataUsingEncoding:NSUTF8StringEncoding];
        defaults=[NSJSONSerialization JSONObjectWithData:data options:0 error:NULL];
        if (![defaults isKindOfClass:NSDictionary.class]) return errSecParam;
        alert.informativeText=@"可单独修改签名、模板或方案。原密钥与两位授权接收人已保存，各组留空即可沿用。已使用的发码次数继续累计。";
    }
    if (openRegistration)
        alert.informativeText=@"用户使用 +86 手机号接收验证码。保存后由运营人员为指定月份启用额度，已用次数保留。密钥保存在本机钥匙串。";
    [alert addButtonWithTitle:@"保存到钥匙串"];[alert addButtonWithTitle:@"取消"];
    NSMutableArray *keys=[NSMutableArray arrayWithArray:@[@"ID",@"Secret",@"Scheme",@"Sign",@"Template"]];
    NSMutableArray *labels=[NSMutableArray arrayWithArray:@[@"AccessKey ID",@"AccessKey Secret",@"短信方案（选填）",@"阿里云短信签名",@"验证码模板 CODE"]];
    if (!openRegistration) {
        [keys addObjectsFromArray:@[@"A",@"B"]];
        [labels addObjectsFromArray:@[@"A 的 +86 手机号",@"B 的 +86 手机号"]];
    }
    [keys addObject:@"Limit"];[labels addObject:openRegistration ? @"每月短信条数上限" : @"本轮短信条数上限"];
    NSView *form=[[[NSView alloc] initWithFrame:NSMakeRect(0,0,450,32*keys.count+16)] autorelease];
    NSMutableArray *fields=[NSMutableArray array];
    for(NSUInteger i=0;i<keys.count;i++){
        CGFloat y=32*(keys.count-i-1)+16; NSTextField *label=[NSTextField labelWithString:labels[i]];
        label.frame=NSMakeRect(0,y,146,24);[form addSubview:label];
        BOOL mask=[@[@"ID",@"Secret",@"A",@"B"] containsObject:keys[i]];
        NSTextField *field=mask ? [[[NSSecureTextField alloc] initWithFrame:NSMakeRect(150,y,298,25)] autorelease] : [[[NSTextField alloc] initWithFrame:NSMakeRect(150,y,298,25)] autorelease];
        field.accessibilityLabel=labels[i];
        if(i==2)field.placeholderString=@"留空使用阿里云默认方案";
        if(i==3)field.placeholderString=@"号码认证控制台中的短信签名名称";
        if(i==4)field.placeholderString=@"与短信签名匹配的验证码模板";
        if([keys[i] isEqual:@"Limit"])field.placeholderString=openRegistration ? @"1–1000000" : @"1–100，请填写本轮允许的总条数";
        if(defaults && mask)field.placeholderString=@"留空沿用已保存的配置";
        if(defaults[keys[i]])field.stringValue=[defaults[keys[i]] description];
        [form addSubview:field];[fields addObject:field];
        if(i>0)[fields[i-1] setNextKeyView:field];
    }
    alert.accessoryView=form;alert.window.initialFirstResponder=fields.firstObject;
    while([alert runModal]==NSAlertFirstButtonReturn) {
        NSMutableDictionary *values=[NSMutableDictionary dictionary];BOOL valid=YES;
        for(NSUInteger i=0;i<keys.count;i++){
            NSString *value=[[(NSTextField *)fields[i] stringValue] stringByTrimmingCharactersInSet:NSCharacterSet.whitespaceAndNewlineCharacterSet];
            BOOL reusable=defaults && [@[@"ID",@"Secret",@"A",@"B"] containsObject:keys[i]];
            if(i!=2 && !reusable && value.length==0)valid=NO;
            values[keys[i]]=value;
        }
        NSString *limit=values[@"Limit"];NSScanner *scanner=[NSScanner scannerWithString:limit];NSInteger count=0;
        if(![scanner scanInteger:&count]||!scanner.isAtEnd||count<1||count>(openRegistration ? 1000000 : 100)) valid=NO;
        if(!valid){alert.informativeText=openRegistration ? @"请填写签名、模板和 1 至 1000000 的月额度。首次配置还需运营密钥。" : @"请填写签名与模板，短信条数上限须为 1 到 100 之间的整数。首次配置还需密钥和两个授权号码。";continue;}
        if(([values[@"ID"] length]==0)!=([values[@"Secret"] length]==0)){
            alert.informativeText=@"请同时填写 AccessKey ID 和 Secret，或同时留空以沿用原密钥。";continue;
        }
        BOOL reuseRecipients=openRegistration || (defaults && ![values[@"A"] length] && ![values[@"B"] length]);
        NSMutableSet *recipients=[NSMutableSet set];
        for(NSString *key in (reuseRecipients ? @[] : @[@"A",@"B"])) {
            NSString *phone=[values[key] stringByReplacingOccurrencesOfString:@" " withString:@""];
            phone=[phone stringByReplacingOccurrencesOfString:@"-" withString:@""];
            if([phone hasPrefix:@"+86"])phone=[phone substringFromIndex:3];
            if([phone rangeOfString:@"^1[0-9]{10}$" options:NSRegularExpressionSearch].location==NSNotFound)valid=NO;
            [recipients addObject:phone];
        }
        if(!valid||(!reuseRecipients && recipients.count!=2)){alert.informativeText=@"请输入两个不同的大陆手机号，每个号码为 11 位，可带 +86。修改配置时也可同时留空以沿用原号码。";continue;}
        if([values[@"Scheme"] length]>20){alert.informativeText=@"短信方案名称最长 20 个字符，也可留空使用默认方案。";continue;}
        values[@"Limit"]=@(count);
        NSData *body=[NSJSONSerialization dataWithJSONObject:values options:0 error:NULL];
        for(NSTextField *field in fields)field.stringValue=@"";
        return copyBytes(body,out,n);
    }
    for(NSTextField *field in fields)field.stringValue=@"";
    return 1;
} }
