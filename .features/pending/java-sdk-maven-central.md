Description: Publish the Java SDK to Maven Central
Authors: [Alan Clucas](https://github.com/Joibel)
Component: General
Issues: 10895

The Java SDK is published to Maven Central as `io.argoproj.workflow:argo-client-java`, as well as to GitHub Packages.
You can add it as a dependency without changing your Maven `settings.xml`, and use it from repository managers that proxy Maven Central but not GitHub Packages.
