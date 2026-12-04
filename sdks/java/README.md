# Java SDK

## Client Library

This provides model and APIs for accessing the Argo Server API rather.

If you wish to access the Kubernetes APIs, you can use the models to do this. You'll need to write your own code to
speak to the API.

The client requires Java 11 or later.

From v4.2.0, the SDK is published to [Maven Central](https://central.sonatype.com/artifact/io.argoproj.workflow/argo-client-java) as well as to GitHub Packages.
Earlier versions are only on GitHub Packages.
Maven Central needs no extra configuration:

```xml
<dependency>
    <groupId>io.argoproj.workflow</groupId>
    <artifactId>argo-client-java</artifactId>
    <version>VERSION</version>
</dependency>
```

Replace `VERSION` with the version of Argo Workflows you run, without the `v` prefix, for example `4.2.0` for `v4.2.0`.

To use GitHub Packages instead, add the repository to your Maven `settings.xml` file: [how to do that](https://docs.github.com/en/packages/working-with-a-github-packages-registry/working-with-the-apache-maven-registry).

## Docs

* [Event service](client/docs/EventServiceApi.md)
* [Sensor service](client/docs/SensorServiceApi.md)
* [Event source service](client/docs/EventSourceServiceApi.md)
* [Info service](client/docs/InfoServiceApi.md )
* [Workflow service](client/docs/WorkflowServiceApi.md)
