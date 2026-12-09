from app.billing import BillingService


def test_billing_charge_smoke():
    svc = BillingService()
    assert svc.charge("acct-1", 500) == "audit:acct-1:500"
