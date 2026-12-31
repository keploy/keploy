package mocknoise

import "testing"

func TestIsWHOField(t *testing.T) {
	wantTrue := []string{
		"customer_id",
		"customer_name",
		"body.customerId",
		"body.tenantID",
		"body.tenantName",
		"header.x-tenant-id",
		"tenant",
		"user.id",
		"body.userName",
		"owner",
		"body.account_number",
		"header.X-Api-Key",
		"header.Authorization",
		"body.orgSlug",
		"body.merchant_id",
		"body.partnerId",
		"body.workspace",
		"body.email",
		"body.phone",
		"body.session_token",
		"body.clientSecret",
		"body.payer_id",
		"body.recipient",
		"body.custid",
		"body.userid",
		"body.acct_id",
		"body.authorId",
		"body.authorizedBy",
		"body.project_id",
		"body.namespace",
		"body.who",
		"body.party",
		"body.patient_id",
		"body.driver_ref",
		"body.guest",
		"body.passenger_id",
		"body.deviceId",
		"body.e_mail",
		"body.hmac",
		"body.uid",
		"body.sub",
		"body.ns",
		"body.pin",
		"body.sid",
		"body.sig",
	}
	for _, path := range wantTrue {
		if !IsWHOField(path) {
			t.Errorf("IsWHOField(%q) = false, want true", path)
		}
	}

	wantFalse := []string{
		"",
		"body.order_id",
		"body.order_num",
		"body.job_id",
		"body.run_id",
		"body.batch_id",
		"body.task_id",
		"parameters.1",
		"args.1",
		"2",
		"key",
		"key.seg.1",
		"url.path.1",
		"path.1",
		"table",
		"collection",
		"topic",
		"queue",
		"op",
		"body.status",
		"body.step",
		"body.timestamp_ns",
		"body.elapsed_ns",
		"body.sub_region",
		"body.pin_count",
	}
	for _, path := range wantFalse {
		if IsWHOField(path) {
			t.Errorf("IsWHOField(%q) = true, want false", path)
		}
	}
}

func TestIsWHOValuePrefix(t *testing.T) {
	wantTrue := []string{
		"cust-24567",
		"CUST-24567",
		"user-4711",
		"user_4711",
		"tenant-550e8400-e29b-41d4-a716-446655440001",
		"tenant:99",
		"acct-12345",
		"acct:99",
		"usr-42",
		"org_100",
		"client-99",
		"merchant-7",
		"partner/88",
		"owner.12",
		"cust24567",
		"user4711",
		"tenant99",
		"customerId-99",
	}
	for _, val := range wantTrue {
		if !IsWHOValuePrefix(val) {
			t.Errorf("IsWHOValuePrefix(%q) = false, want true", val)
		}
	}

	wantFalse := []string{
		"",
		"ORD-20261230-1703",
		"ord-550e8400-e29b-41d4-a716-446655440001",
		"job-4711",
		"JOB_4711",
		"run:99",
		"batch-20261230-01",
		"task-12345",
		"550e8400-e29b-41d4-a716-446655440001",
		"24567",
		"acme",
		"alice",
		"customer",
	}
	for _, val := range wantFalse {
		if IsWHOValuePrefix(val) {
			t.Errorf("IsWHOValuePrefix(%q) = true, want false", val)
		}
	}
}
