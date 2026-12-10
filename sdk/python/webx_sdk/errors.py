from __future__ import annotations

from typing import Optional


class WebXError(Exception):
    """API error — carries HTTP status and webx's stable error `code`.

    code: payment_required | quota_exceeded | concurrency_limit | timeout |
    connection | … (empty when the server sent none).
    """

    def __init__(self, message: str, status: int = 0, code: str = "",
                 payment: Optional[dict] = None):
        super().__init__(message)
        self.status = status
        self.code = code
        self.payment = payment    # x402/AP2 metadata when code=payment_required
