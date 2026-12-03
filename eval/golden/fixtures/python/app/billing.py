from app.decorators import retry_on_conflict
from app.mixins import AuditMixin, BaseService


class BillingService(AuditMixin, BaseService):
    """Billing processor resolving charge via C3 MRO and retry decorator."""

    @retry_on_conflict
    def charge(self, account_id: str, cents: int) -> str:
        if cents <= 0:
            raise ValueError("cents must be positive")
        return super().charge(account_id, cents)
