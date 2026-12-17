---
workflow: "deploy"
order: 2
anchor: "resolve-settings-and-bring-up-dependencies"
title: "Resolve settings and bring up dependencies"
chapter: "Configure"
figure: "Route a production deployment"
caption: "The startup configuration and provider contracts define readiness."
guide: "/Configuration/#sources-and-precedence"
question: "Inspect this step"
details: ["Use the exact setting names and defaults in Configuration. Compose provisions PostgreSQL and mounts the private YAML file read-only."]
---

Set startup options in `config.yaml` and manage runtime policy in the private control portal. Check PostgreSQL, the embedding configuration, provider capacity, and the listener bindings before exposing traffic. With Compose, set the [PostgreSQL server tuning]({{ '/Configuration/#compose-server-tuning' | relative_url }}) variables before the `postgres` container starts; a later change applies only after the container is recreated.
