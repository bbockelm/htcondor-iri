"""ASGI entry point for the reference implementation under the harness.

The reference serves its OpenAPI document only at /api/v2/openapi.json, which
is what amscrot's version prober reads. IRI's validator
(verification/site-validation.py) reads <site>/openapi.json, so this module
adds that one alias and changes nothing else.
"""
from app.main import APP


@APP.get("/openapi.json", include_in_schema=False)
def _root_openapi():
    return APP.openapi()
