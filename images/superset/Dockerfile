# Bareplane's reviewed Superset image recipe: the official image plus the
# hash-pinned Postgres and Trino drivers Superset needs here. Build it in your
# own pipeline, push it to your registry, and pin the pushed digest in
# spec.superset.image. CI builds this exact file for the disposable drill.
FROM apache/superset:6.1.0@sha256:16b50bbef6648912a79e3293d418fefa743ce555d36c5af6b85d859119ed7f88
USER root
COPY requirements.txt /tmp/bareplane-superset-requirements.txt
RUN uv pip install --python /app/.venv/bin/python --no-cache --require-hashes --no-deps \
        -r /tmp/bareplane-superset-requirements.txt \
    && rm /tmp/bareplane-superset-requirements.txt \
    && /app/.venv/bin/python -c "import psycopg2, trino.sqlalchemy"
USER superset
