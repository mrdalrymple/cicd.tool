Make a plan to build a tool that will be used for CICD. ask me any clarifying questions.
use golang unless you determine a better language (rust?).
the tool should be configuration as code only.
the startup should ask for a repo, or make one for the user -- let's call this the platform repo. suggest a better name if you have one.
everything changed in the gui should be reflected in the platform repo.
this tool should be able to be ran locally by users or hosted remotely (webpage).
locally should be able to use a gui (webpage) or a cli to perform work.
create an agents.md that will be helpful for other LLMs adding features to this tool.
create a requirements.md that LLMs should read to adhere to, but write back to if given new information.
the code should be structured so writing updates to the tool should be fast -- only needing to run unit tests for verification.
integration tests can be added, but should only be ran if the changes affects them, or only run targeted integration tests during development.
this cicd tool should focus on having a high level of abstractions - minimize the specifics the target repos (the repos we will be building) need to put into their in-source pipeline file.
the cicd tool should be able to have it's own pipelines configured in the platform repo for tasks that need to work on the target repos, but don't belong in them (business logic).
the readme should be very concise and user friendly -- focused on getting the user up and running quickly. the tool shouldn't be complex, it should be simple.
any additional feature information could go into a separate, more detailed readme (unknown what to call this file).
the cicd tool should be able to be ran on windows and linux, it should be able to build target projects on windows and linux.
while we can plan to have persistent runners in the future, the first target is to have all pipeline only support building via kubernetes.
the configuration for the infrastructure can be done in a separate repo to the platform repo, or as part of it.
the configuration for the infrastructure should never be in the target repos.
builds should focus on 1 build per commit -- there shouldn't need to be multiple builds per commit. while we might not allow for rebuilds in the initial ui, our internal architecture should support the ability to have multiple runs for a single commit.
the cicd should support taking in webhooks to trigger builds -- internally this should be plug and play where we can support multiple types of webhooks from different git hosting tools.
the cicd should be git focused, rather than other repo tools, but internally if it is simple, we should be open to supporting other source control tools so long as it doesn't break the architecture
when adding a new target repo, the branches and the head commit should be cached into a database
the database with regards repo information and builds should be more of a cache -- if it was wiped it all could be re-added
the ui should be more about visualizing details about builds and repos and searching -- there should be some actions the user can do like:
- starting a build for a commit that doesn't have a build associated with it
- if there are no inputs to the build, it doesn't matter who started it and doesn't need to be recorded

the target repo pipeline should support the following behaviors:
- define container file (dockerfile) that should be built for the stage(s) to be ran on
- a dockerfile should not need to be rebuilt for every build, it should be able to find it in a configurable container store
  + it should be tagged with the sha of the container file that created it
  + they should be able to be rebuilt
- stages should have optional input and output boxes which are defined by lists of files that can be stashed between stages
- stages should run on separate containers
- stages should be ran in order of dependencies
- stages should define their input and output files which defines their dependencies
- there should be an artifact storage feature -- the pipeline file defines the files that go into the package but not where the package goes and how it's packaged up
- the package rules should be defined at the platform repo (like configuring artifact storage mechanism and rules for where they should be placed based)
  + there can be a default which is stored on the file system where this cicd is running
- how the dockerfiles get built should be handled be an external service -- configured in the platform repo
  + linux is easy because k8s docker in docker
  + windows needs physical machines to run commands to build the containers -- this is an open that we can focus on later if we don't have a solution yet
- the input and output files should be saved and packaged outside the "workspace" (which is where the source is located)
  + full workspace structure should be something like this (suggest something better):
    - /repo
    - /inbox
    - /outbox
  + trying to not pollute the directory where the source is checked out

[example: target pipeline]

stages:
  build_stage:
    container: ./build/Dockerfile
    steps:
      - ./build.sh
    outbox:
      - mytool.lib
      - mytool

  installer_stage:
    container: ./build/Dockerfile
    inbox:
      - build_stage
    steps:
      - ./build-installer.sh --binaries {build_stage}
    outbox:
      - build/bin/mytool-installer

  package:
    container: ./build/Dockerfile
    inbox:
      - build_stage
      - installer_stage
    steps:
      - archive:
        - {build_stage}/* => /raw_binaries/
        - {installer_stage} => /

[/example]

open: how do we handle credentials? this would be needed for steps like signing

