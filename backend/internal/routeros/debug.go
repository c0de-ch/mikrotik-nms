package routeros

// RawCommand runs a command on run and returns the raw key-value maps for
// each reply sentence.
func RawCommand(run Runner, command string) ([]map[string]string, error) {
	reply, err := run.Run(command)
	if err != nil {
		return nil, err
	}
	var results []map[string]string
	for _, re := range reply.Re {
		results = append(results, GetSentenceMap(re))
	}
	return results, nil
}
