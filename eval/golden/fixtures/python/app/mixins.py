class BaseService:
    def charge(self, account_id: str, cents: int) -> str:
        return f"base:{account_id}:{cents}"


class AuditMixin(BaseService):
    def charge(self, account_id: str, cents: int) -> str:
        return f"audit:{account_id}:{cents}"
