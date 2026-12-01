package personalsms

import (
	"errors"
	"testing"

	"github.com/alibabacloud-go/tea/dara"
)

func TestProviderFailureReasonIsContentFree(t *testing.T) {
	for _, tt := range []struct{ code, want string }{
		{"EntityNotExist.SmsTemplateCode", "sms_template"},
		{"EntityNotExist.SmsSignName", "sms_signature"},
		{"isv.PRODUCT_UN_SUBSCRIPT", "service_not_enabled"},
		{"Forbidden.RAM", "ram_permission"},
		{"InvalidAccessKeyId.NotFound", "access_key"},
		{"InvalidParameter.SmsTemplateCode", "sms_template"},
		{"isv.SMS_TEMPLATE_PARAM_ILLEGAL", "template_parameters"},
		{"FUNCTION_NOT_OPENED", "service_not_enabled"},
		{"BUSINESS_LIMIT_CONTROL", "daily_limit"},
		{"isv.BUSINESS_LIMIT_CONTROL", "frequency_limit"},
		{"FREQUENCY_FAIL", "frequency_limit"},
		{"biz.FREQUENCY", "frequency_limit"},
		{"isp.QPS_LIMIT", "service_busy"},
		{"MOBILE_NUMBER_ILLEGAL", "recipient"},
		{"isv.ValidateFail", "verification_failed"},
		{"INVALID_PARAMETERS", "request_parameters"},
		{"unexpected-detail", "provider_error"},
	} {
		if got := providerFailureReason(tt.code, nil); got != tt.want {
			t.Errorf("response: expected %s, got %s", tt.want, got)
		}
		failure := &dara.SDKError{Code: dara.String(tt.code), Message: dara.String("private message")}
		if got := providerFailureReason("", failure); got != tt.want {
			t.Errorf("SDK error: expected %s, got %s", tt.want, got)
		}
	}
	if got := providerFailureReason("", errors.New("private transport detail")); got != "provider_transport" {
		t.Fatal("transport detail escaped")
	}
	if templateFamily("SMS_123456") != "standard_sms" || templateFamily("100001") != "number_authentication_numeric" {
		t.Fatal("wrong template family")
	}
}
